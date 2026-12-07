package node

import (
	"context"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"
)

type UsageSender interface {
	SendUsage(context.Context, UsageEvent) error
}

type ReliableUsageReporter struct {
	sender      UsageSender
	timeout     time.Duration
	mu          sync.Mutex
	pending     map[string]*pendingUsage
	wake        chan struct{}
	now         func() time.Time
	backoffBase time.Duration
	backoffMax  time.Duration
}

type pendingUsage struct {
	started     *UsageEvent
	update      *UsageEvent
	ended       *UsageEvent
	nextAttempt time.Time
	backoff     time.Duration
}

func NewReliableUsageReporter(sender UsageSender, timeout time.Duration) *ReliableUsageReporter {
	return &ReliableUsageReporter{sender: sender, timeout: timeout, pending: make(map[string]*pendingUsage), wake: make(chan struct{}, 1),
		now: time.Now, backoffBase: time.Second, backoffMax: 30 * time.Second}
}

func (r *ReliableUsageReporter) Report(event UsageEvent) {
	if event.Type != "started" && event.Type != "usage" && event.Type != "ended" {
		return
	}
	r.mu.Lock()
	pending := r.pending[event.TunnelID]
	if pending == nil {
		pending = &pendingUsage{nextAttempt: r.now()}
		r.pending[event.TunnelID] = pending
	}
	copyEvent := event
	switch event.Type {
	case "started":
		if pending.ended == nil {
			pending.started = &copyEvent
		}
	case "usage":
		if pending.ended == nil {
			pending.update = &copyEvent
		}
	case "ended":
		// A cumulative end report supersedes earlier reports for this tunnel.
		pending.started = nil
		pending.update = nil
		pending.ended = &copyEvent
	}
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *ReliableUsageReporter) Pending() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pending)
}

func (r *ReliableUsageReporter) Run(ctx context.Context) {
	for ctx.Err() == nil {
		event, wait, ok := r.next()
		if !ok {
			var timer *time.Timer
			var ready <-chan time.Time
			if wait > 0 {
				timer = time.NewTimer(wait)
				ready = timer.C
			}
			select {
			case <-ctx.Done():
			case <-r.wake:
			case <-ready:
			}
			if timer != nil {
				timer.Stop()
			}
			continue
		}
		sendCtx, cancel := context.WithTimeout(ctx, r.timeout)
		err := r.sender.SendUsage(sendCtx, event)
		cancel()
		var status *HTTPStatusError
		switch {
		case err == nil:
			r.complete(event)
		case errors.As(err, &status) && permanentUsageStatus(status.StatusCode):
			// Never log the error, HTTP body, ticket, or node credential.
			log.Printf("dropping usage report tunnel=%s type=%s status=%d", event.TunnelID, event.Type, status.StatusCode)
			r.complete(event)
		default:
			r.retryLater(event)
		}
	}
}

func permanentUsageStatus(status int) bool {
	return status >= 400 && status < 500 && status != http.StatusUnauthorized && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests
}

// Choose the earliest due tunnel, regardless of event type. A failed tunnel's
// deadline advances independently, so it cannot starve another tunnel's reports.
func (r *ReliableUsageReporter) next() (UsageEvent, time.Duration, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var earliest *pendingUsage
	for _, pending := range r.pending {
		if earliest == nil || pending.nextAttempt.Before(earliest.nextAttempt) {
			earliest = pending
		}
	}
	if earliest == nil {
		return UsageEvent{}, 0, false
	}
	if wait := earliest.nextAttempt.Sub(r.now()); wait > 0 {
		return UsageEvent{}, wait, false
	}
	if earliest.ended != nil {
		return *earliest.ended, 0, true
	}
	if earliest.started != nil {
		return *earliest.started, 0, true
	}
	return *earliest.update, 0, true
}

func (r *ReliableUsageReporter) retryLater(event UsageEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	pending := r.pending[event.TunnelID]
	if pending == nil {
		return
	}
	if pending.backoff == 0 {
		pending.backoff = r.backoffBase
	} else {
		pending.backoff *= 2
	}
	if pending.backoff > r.backoffMax {
		pending.backoff = r.backoffMax
	}
	pending.nextAttempt = r.now().Add(pending.backoff)
}

func (r *ReliableUsageReporter) complete(event UsageEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	pending := r.pending[event.TunnelID]
	if pending == nil {
		return
	}
	switch event.Type {
	case "ended":
		if pending.ended != nil && usageEqual(*pending.ended, event) {
			pending.ended = nil
		}
	case "started":
		if pending.started != nil && usageEqual(*pending.started, event) {
			pending.started = nil
		}
	case "usage":
		if pending.update != nil && usageEqual(*pending.update, event) {
			pending.update = nil
		}
	}
	if pending.started == nil && pending.update == nil && pending.ended == nil {
		delete(r.pending, event.TunnelID)
	} else {
		pending.backoff = 0
		pending.nextAttempt = r.now()
	}
}

func usageEqual(a, b UsageEvent) bool {
	return a.Type == b.Type && a.TunnelID == b.TunnelID &&
		a.BytesClientToServer == b.BytesClientToServer && a.BytesServerToClient == b.BytesServerToClient &&
		a.CloseCode == b.CloseCode
}
