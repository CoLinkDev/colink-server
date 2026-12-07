package token

import (
	"crypto/ed25519"
	"errors"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

func TestIssueVerifyRoundTripAndReplay(t *testing.T) {
	issuer, verifier, now, request := testTicketFixture(t)
	issued, err := issuer.Issue(request)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := verifier.Verify(issued.Value)
	if err != nil {
		t.Fatalf("verify issued ticket: %v", err)
	}
	if claims.TunnelID != request.TunnelID || claims.Subject != request.AccountID || claims.Side != request.Side || claims.NodeID != request.NodeID {
		t.Fatalf("unexpected claims: %+v", claims)
	}
	if _, err := verifier.Verify(issued.Value); !errors.Is(err, ErrTicketReplay) {
		t.Fatalf("expected replay rejection, got %v", err)
	}

	// Single use remains enforced after exp but inside the skew window.
	*now = issued.ExpiresAt.Add(10 * time.Second)
	if _, err := verifier.Verify(issued.Value); !errors.Is(err, ErrTicketReplay) {
		t.Fatalf("expected replay inside skew window to be rejected, got %v", err)
	}
}

func TestTicketHeaderAndKeyValidation(t *testing.T) {
	issuer, verifier, _, request := testTicketFixture(t)
	issued, err := issuer.Issue(request)
	if err != nil {
		t.Fatal(err)
	}

	claims, err := issuerClaims(issued.Value, issuer.key)
	if err != nil {
		t.Fatal(err)
	}
	wrongType := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	wrongType.Header["kid"] = issuer.kid
	wrongType.Header["typ"] = "JWT"
	wrongTypeValue, err := wrongType.SignedString(issuer.key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifier.Verify(wrongTypeValue); !errors.Is(err, ErrInvalidTicket) {
		t.Fatalf("expected mixed typ rejection, got %v", err)
	}

	_, otherPrivate, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	unknown := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	unknown.Header["kid"] = "unknown"
	unknown.Header["typ"] = TicketType
	unknownValue, err := unknown.SignedString(otherPrivate)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifier.Verify(unknownValue); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("expected unknown kid rejection, got %v", err)
	}

	none := jwt.NewWithClaims(jwt.SigningMethodNone, claims)
	none.Header["kid"] = issuer.kid
	none.Header["typ"] = TicketType
	noneValue, err := none.SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifier.Verify(noneValue); !errors.Is(err, ErrInvalidTicket) {
		t.Fatalf("expected none rejection, got %v", err)
	}
}

func TestTicketTimeBoundaries(t *testing.T) {
	issuer, _, now, request := testTicketFixture(t)
	issued, err := issuer.Issue(request)
	if err != nil {
		t.Fatal(err)
	}

	newVerifier := func(at time.Time) *Verifier {
		public := issuer.key.Public().(ed25519.PublicKey)
		verifier, err := NewVerifier(map[string]ed25519.PublicKey{issuer.kid: public}, request.NodeID)
		if err != nil {
			t.Fatal(err)
		}
		verifier.SetClock(func() time.Time { return at })
		return verifier
	}

	if _, err := newVerifier(issued.ExpiresAt.Add(ClockSkew - time.Second)).Verify(issued.Value); err != nil {
		t.Fatalf("expected ticket inside expiry skew to pass: %v", err)
	}
	if _, err := newVerifier(issued.ExpiresAt.Add(ClockSkew)).Verify(issued.Value); !errors.Is(err, ErrTicketExpired) {
		t.Fatalf("expected expiry at skew boundary, got %v", err)
	}

	// Isolate the half-open acc check with a signed claim whose exp remains valid.
	claims, err := issuerClaims(issued.Value, issuer.key)
	if err != nil {
		t.Fatal(err)
	}
	acc := now.UTC().Add(5 * time.Minute).Truncate(time.Millisecond)
	claims.AcceptanceDeadlineMS = acc.UnixMilli()
	claims.ExpiresAt = jwt.NewNumericDate(acc.Add(time.Minute))
	value := signClaims(t, issuer, claims)
	if _, err := newVerifier(acc.Add(-time.Millisecond)).Verify(value); err != nil {
		t.Fatalf("expected acc-1ms to pass: %v", err)
	}
	if _, err := newVerifier(acc).Verify(value); !errors.Is(err, ErrAcceptanceClosed) {
		t.Fatalf("expected acc boundary rejection, got %v", err)
	}
	if _, err := newVerifier(acc.Add(time.Millisecond)).Verify(value); !errors.Is(err, ErrAcceptanceClosed) {
		t.Fatalf("expected post-acc rejection, got %v", err)
	}
}

func TestTicketNodeBinding(t *testing.T) {
	issuer, _, _, request := testTicketFixture(t)
	issued, err := issuer.Issue(request)
	if err != nil {
		t.Fatal(err)
	}
	public := issuer.key.Public().(ed25519.PublicKey)

	wrongNode, _ := NewVerifier(map[string]ed25519.PublicKey{issuer.kid: public}, uuid.NewString())
	if _, err := wrongNode.Verify(issued.Value); !errors.Is(err, ErrWrongNode) {
		t.Fatalf("expected node mismatch, got %v", err)
	}
}

func TestReplaceKeysWithoutRestart(t *testing.T) {
	issuer, verifier, _, request := testTicketFixture(t)
	_, nextPrivate, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	nextIssuer, err := NewIssuer("next", nextPrivate, issuer.ticketTTL)
	if err != nil {
		t.Fatal(err)
	}
	nextIssuer.SetClock(issuer.now)
	issued, err := nextIssuer.Issue(request)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifier.Verify(issued.Value); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("expected unknown key before update, got %v", err)
	}
	verifier.ReplaceKeys(map[string]ed25519.PublicKey{"next": nextPrivate.Public().(ed25519.PublicKey)})
	if _, err := verifier.Verify(issued.Value); err != nil {
		t.Fatalf("expected updated key to verify without restart: %v", err)
	}
}

func TestEmptyKeyStoreRejectsUntilHeartbeatUpdate(t *testing.T) {
	issuer, _, now, request := testTicketFixture(t)
	issued, err := issuer.Issue(request)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := NewVerifier(nil, request.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	verifier.SetClock(func() time.Time { return *now })
	if _, err := verifier.Verify(issued.Value); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("expected empty key store rejection, got %v", err)
	}
	verifier.ReplaceKeys(map[string]ed25519.PublicKey{issuer.kid: issuer.key.Public().(ed25519.PublicKey)})
	if _, err := verifier.Verify(issued.Value); err != nil {
		t.Fatalf("expected heartbeat key update to enable verification: %v", err)
	}
}

func TestStricterLimits(t *testing.T) {
	a := Limits{MaxDurationSec: 100, IdleSec: 20, MaxBytes: 0, PairingSec: 30, StallSec: 60}
	b := Limits{MaxDurationSec: 90, IdleSec: 30, MaxBytes: 1000, PairingSec: 20, StallSec: 70}
	got := StricterLimits(a, b)
	want := (Limits{MaxDurationSec: 90, IdleSec: 20, MaxBytes: 1000, PairingSec: 20, StallSec: 60})
	if got != want {
		t.Fatalf("unexpected stricter limits: got %+v want %+v", got, want)
	}
}

func testTicketFixture(t *testing.T) (*Issuer, *Verifier, *time.Time, IssueRequest) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)
	issuer, err := NewIssuer("current", private, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	issuer.SetClock(func() time.Time { return now })
	request := IssueRequest{
		AccountID: uuid.NewString(), TunnelID: uuid.NewString(), NodeID: uuid.NewString(),
		DeviceID: uuid.NewString(), Side: "requester", ExchangeUntil: now.Add(2 * time.Minute),
		Limits: Limits{MaxDurationSec: 21600, IdleSec: 120, MaxBytes: 0, PairingSec: 30, StallSec: 60},
	}
	verifier, err := NewVerifier(map[string]ed25519.PublicKey{"current": public}, request.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	verifier.SetClock(func() time.Time { return now })
	return issuer, verifier, &now, request
}

func issuerClaims(value string, key ed25519.PrivateKey) (Claims, error) {
	claims := Claims{}
	_, err := jwt.ParseWithClaims(value, &claims, func(*jwt.Token) (any, error) {
		return key.Public(), nil
	}, jwt.WithoutClaimsValidation())
	return claims, err
}

func signClaims(t *testing.T, issuer *Issuer, claims Claims) string {
	t.Helper()
	signed := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	signed.Header["kid"] = issuer.kid
	signed.Header["typ"] = TicketType
	value, err := signed.SignedString(issuer.key)
	if err != nil {
		t.Fatal(err)
	}
	return value
}
