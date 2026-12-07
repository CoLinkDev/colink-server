package token

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

const (
	IssuerName = "colink-coordinator"
	TicketType = "colink-tunnel-ticket+jwt"

	ClockSkew       = 30 * time.Second
	RetentionMargin = 2 * time.Second
)

var (
	ErrInvalidTicket     = errors.New("invalid tunnel ticket")
	ErrUnknownKey        = errors.New("unknown tunnel ticket key")
	ErrTicketExpired     = errors.New("tunnel ticket expired")
	ErrTicketNotYetValid = errors.New("tunnel ticket issued in the future")
	ErrAcceptanceClosed  = errors.New("tunnel acceptance deadline passed")
	ErrTicketReplay      = errors.New("tunnel ticket replay")
	ErrWrongNode         = errors.New("tunnel ticket for another node instance")
	ErrExchangeClosed    = errors.New("ticket exchange closed")
)

type Limits struct {
	MaxDurationSec int64 `json:"maxDurationSec"`
	IdleSec        int64 `json:"idleSec"`
	MaxBytes       int64 `json:"maxBytes"`
	PairingSec     int64 `json:"pairingSec"`
	StallSec       int64 `json:"stallSec"`
}

func (l Limits) Valid() bool {
	return l.MaxDurationSec > 0 && l.IdleSec > 0 && l.MaxBytes >= 0 && l.PairingSec > 0 && l.StallSec > 0
}

func StricterLimits(a Limits, b Limits) Limits {
	return Limits{
		MaxDurationSec: minimumPositive(a.MaxDurationSec, b.MaxDurationSec),
		IdleSec:        minimumPositive(a.IdleSec, b.IdleSec),
		MaxBytes:       minimumNonZero(a.MaxBytes, b.MaxBytes),
		PairingSec:     minimumPositive(a.PairingSec, b.PairingSec),
		StallSec:       minimumPositive(a.StallSec, b.StallSec),
	}
}

func minimumPositive(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

func minimumNonZero(a, b int64) int64 {
	if a == 0 {
		return b
	}
	if b == 0 {
		return a
	}
	return minimumPositive(a, b)
}

type Claims struct {
	TunnelID             string `json:"tid"`
	NodeID               string `json:"node"`
	DeviceID             string `json:"dev"`
	Side                 string `json:"side"`
	AcceptanceDeadlineMS int64  `json:"acc"`
	Limits               Limits `json:"lim"`
	jwt.RegisteredClaims
}

func (c *Claims) AcceptanceDeadline() time.Time {
	return time.UnixMilli(c.AcceptanceDeadlineMS).UTC()
}

type IssueRequest struct {
	AccountID     string
	TunnelID      string
	NodeID        string
	DeviceID      string
	Side          string
	ExchangeUntil time.Time
	Limits        Limits
}

type IssuedTicket struct {
	Value     string
	ExpiresAt time.Time
	Claims    Claims
}

type Issuer struct {
	kid       string
	key       ed25519.PrivateKey
	ticketTTL time.Duration
	now       func() time.Time
}

func NewIssuer(kid string, key ed25519.PrivateKey, ticketTTL time.Duration) (*Issuer, error) {
	if kid == "" || len(key) != ed25519.PrivateKeySize || ticketTTL <= 0 {
		return nil, fmt.Errorf("invalid tunnel ticket issuer configuration")
	}
	return &Issuer{kid: kid, key: append(ed25519.PrivateKey(nil), key...), ticketTTL: ticketTTL, now: time.Now}, nil
}

func (i *Issuer) SetClock(now func() time.Time) {
	if now != nil {
		i.now = now
	}
}

func (i *Issuer) Issue(req IssueRequest) (*IssuedTicket, error) {
	instant := i.now().UTC()
	now := instant.Truncate(time.Second)
	exchangeUntil := req.ExchangeUntil.UTC()
	if !instant.Before(exchangeUntil) {
		return nil, ErrExchangeClosed
	}
	if !validIssueRequest(req) {
		return nil, fmt.Errorf("%w: malformed claims", ErrInvalidTicket)
	}

	expiresAt := now.Add(i.ticketTTL)
	claims := Claims{
		TunnelID: req.TunnelID, NodeID: req.NodeID,
		DeviceID: req.DeviceID, Side: req.Side,
		AcceptanceDeadlineMS: exchangeUntil.Add(i.ticketTTL + ClockSkew).UnixMilli(),
		Limits:               req.Limits,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer: IssuerName, Subject: req.AccountID, ID: uuid.NewString(),
			IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(expiresAt),
		},
	}
	ticket := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	ticket.Header["kid"] = i.kid
	ticket.Header["typ"] = TicketType
	value, err := ticket.SignedString(i.key)
	if err != nil {
		return nil, fmt.Errorf("sign tunnel ticket: %w", err)
	}
	return &IssuedTicket{Value: value, ExpiresAt: expiresAt, Claims: claims}, nil
}

func validIssueRequest(req IssueRequest) bool {
	for _, value := range []string{req.AccountID, req.TunnelID, req.NodeID, req.DeviceID} {
		if parsed, err := uuid.Parse(value); err != nil || parsed.Version() != 4 {
			return false
		}
	}
	return (req.Side == "requester" || req.Side == "peer") && req.Limits.Valid()
}

type Verifier struct {
	mu     sync.Mutex
	keys   map[string]ed25519.PublicKey
	nodeID string
	now    func() time.Time
	used   map[string]time.Time
}

func NewVerifier(keys map[string]ed25519.PublicKey, nodeID string) (*Verifier, error) {
	parsed, err := uuid.Parse(nodeID)
	if err != nil || parsed.Version() != 4 {
		return nil, fmt.Errorf("invalid tunnel ticket verifier configuration")
	}
	v := &Verifier{nodeID: parsed.String(), now: time.Now, used: make(map[string]time.Time)}
	v.ReplaceKeys(keys)
	return v, nil
}

func (v *Verifier) SetClock(now func() time.Time) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if now != nil {
		v.now = now
	}
}

func (v *Verifier) ReplaceKeys(keys map[string]ed25519.PublicKey) {
	copyKeys := make(map[string]ed25519.PublicKey, len(keys))
	for kid, key := range keys {
		copyKeys[kid] = append(ed25519.PublicKey(nil), key...)
	}
	v.mu.Lock()
	v.keys = copyKeys
	v.mu.Unlock()
}

// ParseSigned verifies the protected header, signature, issuer, node instance,
// and structural claims. It intentionally defers time and replay validation so
// the relay can apply the protocol's 409-before-expiry precedence for known
// paired or ended tunnels.
func (v *Verifier) ParseSigned(value string) (*Claims, error) {
	v.mu.Lock()
	keys := make(map[string]ed25519.PublicKey, len(v.keys))
	for kid, key := range v.keys {
		keys[kid] = key
	}
	v.mu.Unlock()

	claims := &Claims{}
	parsed, err := jwt.ParseWithClaims(value, claims, func(ticket *jwt.Token) (any, error) {
		if ticket.Method != jwt.SigningMethodEdDSA || ticket.Header["alg"] != jwt.SigningMethodEdDSA.Alg() {
			return nil, ErrInvalidTicket
		}
		if typ, ok := ticket.Header["typ"].(string); !ok || typ != TicketType {
			return nil, ErrInvalidTicket
		}
		kid, ok := ticket.Header["kid"].(string)
		if !ok || kid == "" {
			return nil, ErrInvalidTicket
		}
		key, ok := keys[kid]
		if !ok {
			return nil, ErrUnknownKey
		}
		return key, nil
	}, jwt.WithValidMethods([]string{jwt.SigningMethodEdDSA.Alg()}), jwt.WithoutClaimsValidation())
	if err != nil || !parsed.Valid {
		if errors.Is(err, ErrUnknownKey) {
			return nil, ErrUnknownKey
		}
		return nil, fmt.Errorf("%w: %v", ErrInvalidTicket, err)
	}
	if claims.Issuer != IssuerName || claims.Subject == "" || claims.ID == "" || claims.IssuedAt == nil || claims.ExpiresAt == nil {
		return nil, ErrInvalidTicket
	}
	for _, value := range []string{claims.Subject, claims.TunnelID, claims.NodeID, claims.DeviceID, claims.ID} {
		if parsed, err := uuid.Parse(value); err != nil || parsed.Version() != 4 {
			return nil, ErrInvalidTicket
		}
	}
	if claims.NodeID != v.nodeID {
		return nil, ErrWrongNode
	}
	if (claims.Side != "requester" && claims.Side != "peer") || claims.AcceptanceDeadlineMS <= 0 || !claims.Limits.Valid() {
		return nil, ErrInvalidTicket
	}
	if !claims.ExpiresAt.After(claims.IssuedAt.Time) {
		return nil, ErrInvalidTicket
	}
	return claims, nil
}

func (v *Verifier) Accept(claims *Claims) error {
	v.mu.Lock()
	defer v.mu.Unlock()

	now := v.now().UTC()
	if !now.Before(claims.ExpiresAt.Time.Add(ClockSkew)) {
		return ErrTicketExpired
	}
	if now.Before(claims.IssuedAt.Time.Add(-ClockSkew)) {
		return ErrTicketNotYetValid
	}
	if !now.Before(claims.AcceptanceDeadline()) {
		return ErrAcceptanceClosed
	}
	for jti, retainUntil := range v.used {
		if !now.Before(retainUntil) {
			delete(v.used, jti)
		}
	}
	if _, exists := v.used[claims.ID]; exists {
		return ErrTicketReplay
	}
	v.used[claims.ID] = claims.ExpiresAt.Time.Add(ClockSkew + RetentionMargin)
	return nil
}

func (v *Verifier) Verify(value string) (*Claims, error) {
	claims, err := v.ParseSigned(value)
	if err != nil {
		return nil, err
	}
	if err := v.Accept(claims); err != nil {
		return nil, err
	}
	return claims, nil
}
