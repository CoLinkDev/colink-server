package node

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestHeartbeatReplacesKeysAndDiscardsLateResponse(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(nil)
	old, _, _ := ed25519.GenerateKey(nil)
	store := NewKeyStore(map[string]ed25519.PublicKey{"old": old})
	var mu sync.Mutex
	late := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-node" {
			t.Error("missing node authentication")
		}
		mu.Lock()
		delay := late
		mu.Unlock()
		if delay {
			time.Sleep(40 * time.Millisecond)
		}
		_ = json.NewEncoder(w).Encode(HeartbeatResponse{Keys: map[string]string{"new": base64.StdEncoding.EncodeToString(pub)}, KeysRevision: "revision"})
	}))
	defer server.Close()
	client := NewHeartbeatClient(server.URL, "test-node", HeartbeatRequest{}, store, time.Second, 20*time.Millisecond)
	if err := client.Send(context.Background()); err != nil {
		t.Fatal(err)
	}
	revision, keys := store.Snapshot()
	if revision != "revision" || len(keys) != 1 || keys["old"] != nil {
		t.Fatal("key set was not replaced")
	}
	store.Replace("previous", map[string]ed25519.PublicKey{"old": old})
	mu.Lock()
	late = true
	mu.Unlock()
	if err := client.Send(context.Background()); err == nil {
		t.Fatal("late heartbeat accepted")
	}
	revision, _ = store.Snapshot()
	if revision != "previous" {
		t.Fatal("late response overwrote keys")
	}
}

type retrySender struct {
	mu    sync.Mutex
	calls int
	sent  chan UsageEvent
}

func (s *retrySender) SendUsage(ctx context.Context, event UsageEvent) error {
	s.mu.Lock()
	s.calls++
	calls := s.calls
	s.mu.Unlock()
	if calls == 1 {
		return context.DeadlineExceeded
	}
	select {
	case s.sent <- event:
	default:
	}
	return nil
}
func TestReliableUsageRetriesAndEndSupersedesStart(t *testing.T) {
	sender := &retrySender{sent: make(chan UsageEvent, 8)}
	reporter := NewReliableUsageReporter(sender, 20*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reporter.Report(UsageEvent{Type: "started", TunnelID: "one"})
	go reporter.Run(ctx)
	select {
	case event := <-sender.sent:
		if event.Type != "started" {
			t.Fatal(event.Type)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("start was not retried")
	}
	reporter.Report(UsageEvent{Type: "started", TunnelID: "two"})
	reporter.Report(UsageEvent{Type: "ended", TunnelID: "two", BytesClientToServer: 99})
	deadline := time.After(2 * time.Second)
	for {
		select {
		case event := <-sender.sent:
			if event.Type == "ended" && event.TunnelID == "two" {
				return
			}
		case <-deadline:
			t.Fatal("end not delivered")
		}
	}
}

func TestEndEventQueuedDirectly(t *testing.T) {
	r := NewReliableUsageReporter(nil, time.Second)
	r.Report(UsageEvent{Type: "started", TunnelID: "id"})
	r.Report(UsageEvent{Type: "usage", TunnelID: "id", BytesClientToServer: 9})
	r.Report(UsageEvent{Type: "ended", TunnelID: "id", BytesClientToServer: 10})
	event, _, ok := r.next()
	if !ok || event.Type != "ended" || event.BytesClientToServer != 10 {
		t.Fatalf("%+v", event)
	}
	r.complete(event)
	if r.Pending() != 0 {
		t.Fatal("acknowledged event remained queued")
	}
}

func TestProtocolURLAppendsVersionToBasePath(t *testing.T) {
	got, err := ProtocolURL("WSS://EXAMPLE.COM/colink-node/", ProtocolV1)
	if err != nil || got != "wss://example.com/colink-node/tunnel/v1" {
		t.Fatalf("got %q, err=%v", got, err)
	}
	for _, invalid := range []string{"https://example.com", "wss://user@example.com", "wss://example.com/path?query=1"} {
		if _, err := ProtocolURL(invalid, ProtocolV1); err == nil {
			t.Fatalf("accepted invalid base URL %q", invalid)
		}
	}
}
