package node

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

type usageSenderFunc func(context.Context, UsageEvent) error

func (f usageSenderFunc) SendUsage(ctx context.Context, event UsageEvent) error { return f(ctx, event) }

func TestUsageHTTPStatusAndRetryPolicy(t *testing.T) {
	for _, status := range []int{400, 401, 404, 408, 409, 429, 500, 503} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) }))
			defer server.Close()
			client := NewHeartbeatClient(server.URL, "never-log-this", HeartbeatRequest{}, NewKeyStore(nil), time.Second, time.Second)
			err := client.SendUsage(context.Background(), UsageEvent{})
			var result *HTTPStatusError
			if !errors.As(err, &result) || result.StatusCode != status {
				t.Fatalf("HTTP status lost: %v", err)
			}
			calls := make(chan struct{}, 4)
			reporter := NewReliableUsageReporter(usageSenderFunc(func(context.Context, UsageEvent) error { calls <- struct{}{}; return err }), time.Second)
			reporter.backoffBase = 10 * time.Millisecond
			reporter.backoffMax = 20 * time.Millisecond
			reporter.Report(UsageEvent{Type: "ended", TunnelID: "rejected"})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() { reporter.Run(ctx); close(done) }()
			<-calls
			permanent := status == 400 || status == 404 || status == 409
			if permanent {
				select {
				case <-calls:
					t.Fatal("permanent rejection retried")
				case <-time.After(50 * time.Millisecond):
				}
				if reporter.Pending() != 0 {
					t.Fatal("permanently rejected event leaked")
				}
			} else {
				select {
				case <-calls:
				case <-time.After(time.Second):
					t.Fatal("transient failure was not retried")
				}
			}
			cancel()
			<-done
		})
	}
}

func TestUsageBackoffIsCappedAndOtherTunnelsProceed(t *testing.T) {
	now := time.Now()
	reporter := NewReliableUsageReporter(nil, time.Second)
	reporter.now = func() time.Time { return now }
	reporter.Report(UsageEvent{Type: "ended", TunnelID: "failed"})
	event, _, ok := reporter.next()
	if !ok {
		t.Fatal("missing event")
	}
	for _, delay := range []time.Duration{1, 2, 4, 8, 16, 30, 30} {
		reporter.retryLater(event)
		_, wait, ready := reporter.next()
		if ready || wait != delay*time.Second {
			t.Fatalf("backoff=%v ready=%v, expected %v seconds", wait, ready, delay)
		}
		now = now.Add(wait)
	}
	reporter.retryLater(event)
	reporter.Report(UsageEvent{Type: "started", TunnelID: "healthy"})
	other, _, ready := reporter.next()
	if !ready || other.TunnelID != "healthy" {
		t.Fatal("failed end starved healthy tunnel")
	}
	reporter.complete(other)
}

func TestUsageFailureDoesNotBlockOtherReports(t *testing.T) {
	attempted := make(chan string, 4)
	reporter := NewReliableUsageReporter(usageSenderFunc(func(_ context.Context, event UsageEvent) error {
		attempted <- event.TunnelID
		if event.TunnelID == "failed" {
			return &HTTPStatusError{StatusCode: 503}
		}
		return nil
	}), time.Second)
	reporter.Report(UsageEvent{Type: "ended", TunnelID: "failed"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go reporter.Run(ctx)
	<-attempted
	reporter.Report(UsageEvent{Type: "started", TunnelID: "healthy"})
	select {
	case id := <-attempted:
		if id != "healthy" {
			t.Fatal("retry bypassed backoff")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("healthy event waited for failed tunnel's backoff")
	}
}
