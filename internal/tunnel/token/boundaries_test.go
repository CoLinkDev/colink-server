package token

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestIssueUsesExactExchangeDeadline(t *testing.T) {
	issuer, _, now, request := testTicketFixture(t)
	request.ExchangeUntil = now.Add(500 * time.Millisecond)
	*now = request.ExchangeUntil.Add(time.Nanosecond)
	if _, err := issuer.Issue(request); !errors.Is(err, ErrExchangeClosed) {
		t.Fatalf("issued after exact exchange deadline: %v", err)
	}
}
func TestConcurrentSingleUse(t *testing.T) {
	issuer, verifier, _, request := testTicketFixture(t)
	ticket, err := issuer.Issue(request)
	if err != nil {
		t.Fatal(err)
	}
	var accepted atomic.Int32
	var wait sync.WaitGroup
	for i := 0; i < 20; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			if _, err := verifier.Verify(ticket.Value); err == nil {
				accepted.Add(1)
			}
		}()
	}
	wait.Wait()
	if accepted.Load() != 1 {
		t.Fatalf("accepted %d copies", accepted.Load())
	}
}
func TestFutureIssuedAtSkewBoundary(t *testing.T) {
	issuer, verifier, now, request := testTicketFixture(t)
	ticket, err := issuer.Issue(request)
	if err != nil {
		t.Fatal(err)
	}
	*now = ticket.Claims.IssuedAt.Add(-ClockSkew - time.Millisecond)
	if _, err = verifier.Verify(ticket.Value); !errors.Is(err, ErrTicketNotYetValid) {
		t.Fatal(err)
	}
	*now = ticket.Claims.IssuedAt.Add(-ClockSkew)
	if _, err = verifier.Verify(ticket.Value); err != nil {
		t.Fatal(err)
	}
}
