package coordinator

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"colink-server/internal/config"
	"colink-server/internal/model"
	"colink-server/internal/node"
	"colink-server/internal/node/registry"
	"colink-server/internal/pkg"
	"colink-server/internal/tunnel/token"
)

type AllocateRequest struct {
	PeerDeviceID string `json:"peerDeviceId"`
	RequestID    string `json:"requestId"`
}

type AllocationResult struct {
	TunnelID            string `json:"tunnelId"`
	NodeURL             string `json:"nodeUrl"`
	Ticket              string `json:"ticket"`
	TicketExpiresInMS   int64  `json:"ticketExpiresInMs"`
	ExchangeExpiresInMS int64  `json:"exchangeExpiresInMs"`
}

type TicketResult struct {
	TunnelID            string `json:"tunnelId"`
	NodeURL             string `json:"nodeUrl"`
	Ticket              string `json:"ticket"`
	TicketExpiresInMS   int64  `json:"ticketExpiresInMs"`
	ExchangeExpiresInMS int64  `json:"exchangeExpiresInMs"`
}

type AvailabilityResult struct {
	Available bool `json:"available"`
}

type Coordinator struct {
	db         *gorm.DB
	registry   *registry.Registry
	config     config.TunnelConfig
	issuer     *token.Issuer
	now        func() time.Time
	rates      *rateLimiter
	geo        *geoLocator
	lookupHost func(context.Context, string) ([]net.IP, error)
}

func New(db *gorm.DB, nodeRegistry *registry.Registry, cfg config.TunnelConfig) (*Coordinator, error) {
	geo, err := loadGeoLocator(cfg.GeoIPDB)
	if err != nil {
		return nil, err
	}
	coordinator := &Coordinator{db: db, registry: nodeRegistry, config: cfg, now: time.Now, rates: newRateLimiter(), geo: geo, lookupHost: defaultLookupHost}
	key, ok := cfg.SigningKeys[cfg.SigningKID]
	if !ok && !cfg.Enabled {
		return coordinator, nil
	}
	if !ok {
		return nil, fmt.Errorf("current tunnel signing key is not configured")
	}
	issuer, err := token.NewIssuer(cfg.SigningKID, key, cfg.TicketTTL)
	if err != nil {
		return nil, err
	}
	coordinator.issuer = issuer
	return coordinator, nil
}

func (c *Coordinator) SetClock(now func() time.Time) {
	if now == nil {
		return
	}
	c.now = now
	if c.issuer != nil {
		c.issuer.SetClock(now)
	}
}

func (c *Coordinator) Availability(accountID string) (*AvailabilityResult, error) {
	if _, err := uuid.Parse(accountID); err != nil {
		return nil, pkg.InternalError(err)
	}
	if !c.config.Enabled || c.issuer == nil {
		return &AvailabilityResult{Available: false}, nil
	}
	candidates, err := c.registry.Candidates(context.Background(), node.KindTunnel, node.ProtocolV1)
	if err != nil {
		return nil, pkg.InternalError(err)
	}
	if len(candidates) == 0 {
		return &AvailabilityResult{Available: false}, nil
	}
	return &AvailabilityResult{Available: true}, nil
}

func (c *Coordinator) Allocate(accountID, deviceID string, request AllocateRequest) (*AllocationResult, error) {
	return c.AllocateFrom(accountID, deviceID, request, "", "")
}

func (c *Coordinator) AllocateFrom(accountID, deviceID string, request AllocateRequest, requesterIP, peerIP string) (*AllocationResult, error) {
	parsed, err := validateAllocateRequest(accountID, deviceID, request)
	if err != nil {
		return nil, err
	}
	if err := c.ensureOwnedDevice(parsed.accountID, parsed.deviceID); err != nil {
		return nil, err
	}
	if err := c.ensureOwnedDevice(parsed.accountID, parsed.peerDeviceID); err != nil {
		return nil, err
	}
	if parsed.deviceID == parsed.peerDeviceID {
		return nil, appError(http.StatusBadRequest, pkg.CodeInvalidPeer, "invalid peer")
	}
	now := c.now().UTC()
	if !c.rates.Allow("allocate:"+parsed.deviceID.String(), c.config.AllocationRateLimit, time.Minute, now) {
		return nil, rateLimited()
	}
	hash := requestHash(deviceID, request)
	if existing, findErr := c.findByRequest(parsed.accountID, parsed.requestID); findErr == nil {
		return c.retry(existing, hash, parsed.deviceID)
	} else if !errors.Is(findErr, gorm.ErrRecordNotFound) {
		return nil, pkg.InternalError(findErr)
	}
	if !c.config.Enabled || c.issuer == nil {
		return nil, appError(http.StatusServiceUnavailable, pkg.CodeTunnelUnavailable, "tunnel unavailable")
	}
	candidates, err := c.registry.Candidates(context.Background(), node.KindTunnel, node.ProtocolV1)
	if err != nil {
		return nil, pkg.InternalError(err)
	}
	selected := selectNode(candidates, []*node.Location{c.geo.lookup(requesterIP), c.geo.lookup(peerIP)}, func(candidate model.Node) *node.Location {
		return c.nodeLocation(context.Background(), candidate)
	})
	if selected == nil {
		return nil, appError(http.StatusServiceUnavailable, pkg.CodeTunnelUnavailable, "tunnel unavailable")
	}

	var allocation *model.TunnelAllocation
	err = c.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").First(&model.User{}, "id = ?", parsed.accountID).Error; err != nil {
			return err
		}
		var existing model.TunnelAllocation
		if err := tx.Where("account_id = ? AND request_id = ?", parsed.accountID, parsed.requestID).First(&existing).Error; err == nil {
			allocation = &existing
			return nil
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		exhausted, err := c.quotaExhaustedTx(tx, parsed.accountID)
		if err != nil {
			return err
		}
		if exhausted {
			return appError(http.StatusTooManyRequests, pkg.CodeTunnelQuotaExceeded, "tunnel quota exceeded")
		}
		exchangeUntil := c.now().UTC().Add(c.config.ExchangeWindow).Truncate(time.Second)
		nodeURL, err := node.ProtocolURL(selected.BaseURL, node.ProtocolV1)
		if err != nil {
			return err
		}
		record := &model.TunnelAllocation{
			TunnelID: uuid.New(), AccountID: parsed.accountID, RequestID: parsed.requestID,
			RequestHash: hash, RequesterDeviceID: parsed.deviceID, PeerDeviceID: parsed.peerDeviceID,
			NodeID: selected.ID, NodeURL: nodeURL,
			ExchangeUntil: exchangeUntil, CreatedAt: now, UpdatedAt: now,
		}
		insert := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "account_id"}, {Name: "request_id"}}, DoNothing: true}).Create(record)
		if insert.Error != nil {
			return insert.Error
		}
		if insert.RowsAffected == 0 {
			if err := tx.Where("account_id = ? AND request_id = ?", parsed.accountID, parsed.requestID).First(record).Error; err != nil {
				return err
			}
		}
		allocation = record
		return nil
	})
	if err != nil {
		var appErr *pkg.AppError
		if errors.As(err, &appErr) {
			return nil, appErr
		}
		return nil, pkg.InternalError(err)
	}
	if !bytes.Equal(allocation.RequestHash, hash) {
		return nil, appError(http.StatusConflict, pkg.CodeTunnelRequestIDConflict, "request id conflict")
	}
	return c.retry(allocation, hash, parsed.deviceID)
}

func (c *Coordinator) Ticket(accountID, tunnelID, deviceID string) (*TicketResult, error) {
	accountUUID, tunnelUUID, deviceUUID, err := validateTicketRequest(accountID, tunnelID, deviceID)
	if err != nil {
		return nil, err
	}
	if err := c.ensureOwnedDevice(accountUUID, deviceUUID); err != nil {
		return nil, err
	}
	now := c.now().UTC()
	if !c.rates.Allow("ticket-device:"+deviceUUID.String(), c.config.TicketDeviceRateLimit, time.Minute, now) ||
		!c.rates.Allow("ticket-tunnel:"+tunnelUUID.String(), c.config.TicketTunnelRateLimit, time.Minute, now) {
		return nil, rateLimited()
	}
	var allocation model.TunnelAllocation
	if err := c.db.Where("account_id = ? AND tunnel_id = ?", accountUUID, tunnelUUID).First(&allocation).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, appError(http.StatusNotFound, pkg.CodeTunnelNotFound, "tunnel not found")
		}
		return nil, pkg.InternalError(err)
	}
	side := ""
	if allocation.RequesterDeviceID == deviceUUID {
		side = "requester"
	} else if allocation.PeerDeviceID == deviceUUID {
		side = "peer"
	} else {
		return nil, appError(http.StatusNotFound, pkg.CodeTunnelNotFound, "tunnel not found")
	}
	if allocation.CancelledAt != nil || !now.Before(allocation.ExchangeUntil) {
		return nil, appError(http.StatusGone, pkg.CodeTicketExchangeClosed, "ticket exchange closed")
	}
	if allocation.ReleasedAt != nil {
		return nil, appError(http.StatusServiceUnavailable, pkg.CodeTunnelNodeUnavailable, "tunnel node unavailable")
	}
	eligible, err := c.registry.IsEligibleInstance(context.Background(), allocation.NodeID, node.ProtocolV1)
	if err != nil {
		return nil, pkg.InternalError(err)
	}
	if !eligible || c.issuer == nil {
		return nil, appError(http.StatusServiceUnavailable, pkg.CodeTunnelNodeUnavailable, "tunnel node unavailable")
	}
	issued, err := c.issue(&allocation, deviceUUID, side)
	if err != nil {
		return nil, err
	}
	responseNow := c.now().UTC()
	return &TicketResult{
		TunnelID: allocation.TunnelID.String(), NodeURL: allocation.NodeURL, Ticket: issued.Value,
		TicketExpiresInMS:   remainingMilliseconds(issued.ExpiresAt, responseNow),
		ExchangeExpiresInMS: remainingMilliseconds(allocation.ExchangeUntil, responseNow),
	}, nil
}

func (c *Coordinator) retry(allocation *model.TunnelAllocation, hash []byte, deviceID uuid.UUID) (*AllocationResult, error) {
	if !bytes.Equal(allocation.RequestHash, hash) {
		return nil, appError(http.StatusConflict, pkg.CodeTunnelRequestIDConflict, "request id conflict")
	}
	if allocation.CancelledAt != nil || !c.now().UTC().Before(allocation.ExchangeUntil) {
		return nil, appError(http.StatusGone, pkg.CodeTicketExchangeClosed, "ticket exchange closed")
	}
	if allocation.ReleasedAt != nil {
		return nil, appError(http.StatusServiceUnavailable, pkg.CodeTunnelNodeUnavailable, "tunnel node unavailable")
	}
	eligible, err := c.registry.IsEligibleInstance(context.Background(), allocation.NodeID, node.ProtocolV1)
	if err != nil {
		return nil, pkg.InternalError(err)
	}
	if !eligible || c.issuer == nil {
		return nil, appError(http.StatusServiceUnavailable, pkg.CodeTunnelNodeUnavailable, "tunnel node unavailable")
	}
	return c.issueAllocation(allocation, deviceID, "requester")
}

func (c *Coordinator) issueAllocation(allocation *model.TunnelAllocation, deviceID uuid.UUID, side string) (*AllocationResult, error) {
	issued, err := c.issue(allocation, deviceID, side)
	if err != nil {
		return nil, err
	}
	responseNow := c.now().UTC()
	return &AllocationResult{
		TunnelID: allocation.TunnelID.String(), NodeURL: allocation.NodeURL, Ticket: issued.Value,
		TicketExpiresInMS:   remainingMilliseconds(issued.ExpiresAt, responseNow),
		ExchangeExpiresInMS: remainingMilliseconds(allocation.ExchangeUntil, responseNow),
	}, nil
}

func (c *Coordinator) issue(allocation *model.TunnelAllocation, deviceID uuid.UUID, side string) (*token.IssuedTicket, error) {
	issued, err := c.issuer.Issue(token.IssueRequest{
		AccountID: allocation.AccountID.String(), TunnelID: allocation.TunnelID.String(), NodeID: allocation.NodeID.String(),
		DeviceID: deviceID.String(), Side: side,
		ExchangeUntil: allocation.ExchangeUntil,
		Limits: token.Limits{
			MaxDurationSec: int64(c.config.MaxDuration / time.Second), IdleSec: int64(c.config.IdleTimeout / time.Second),
			MaxBytes: c.config.MaxBytes, PairingSec: int64(c.config.PairingTimeout / time.Second),
			StallSec: int64(c.config.StallTimeout / time.Second),
		},
	})
	if errors.Is(err, token.ErrExchangeClosed) {
		return nil, appError(http.StatusGone, pkg.CodeTicketExchangeClosed, "ticket exchange closed")
	}
	if err != nil {
		return nil, pkg.InternalError(err)
	}
	return issued, nil
}

func (c *Coordinator) ensureOwnedDevice(accountID, deviceID uuid.UUID) error {
	var count int64
	if err := c.db.Model(&model.Device{}).Where("id = ? AND user_id = ?", deviceID, accountID).Count(&count).Error; err != nil {
		return pkg.InternalError(err)
	}
	if count == 0 {
		return appError(http.StatusNotFound, pkg.CodeDeviceNotFound, "device not found")
	}
	return nil
}

func (c *Coordinator) findByRequest(accountID, requestID uuid.UUID) (*model.TunnelAllocation, error) {
	var allocation model.TunnelAllocation
	if err := c.db.Where("account_id = ? AND request_id = ?", accountID, requestID).First(&allocation).Error; err != nil {
		return nil, err
	}
	return &allocation, nil
}

func (c *Coordinator) quotaExhausted(accountID uuid.UUID) (bool, error) {
	return c.quotaExhaustedTx(c.db, accountID)
}

func (c *Coordinator) quotaExhaustedTx(db *gorm.DB, accountID uuid.UUID) (bool, error) {
	var count int64
	if err := db.Model(&model.TunnelAllocation{}).
		Where("account_id = ? AND ended_at IS NULL AND released_at IS NULL", accountID).Count(&count).Error; err != nil {
		return false, err
	}
	if count >= int64(c.config.ConcurrentLimit) {
		return true, nil
	}
	if c.config.DailyBytesLimit > 0 {
		var usage model.TunnelDailyUsage
		date := c.now().UTC().Truncate(24 * time.Hour)
		err := db.Where("account_id = ? AND usage_date = ?", accountID, date).First(&usage).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return false, err
		}
		if err == nil && usage.Bytes >= c.config.DailyBytesLimit {
			return true, nil
		}
	}
	return false, nil
}

type parsedAllocation struct {
	accountID, deviceID, peerDeviceID, requestID uuid.UUID
}

func validateAllocateRequest(accountID, deviceID string, request AllocateRequest) (parsedAllocation, error) {
	values := []string{accountID, deviceID, request.PeerDeviceID, request.RequestID}
	parsed := make([]uuid.UUID, len(values))
	for index, value := range values {
		id, err := uuid.Parse(value)
		if err != nil || id.Version() != 4 {
			return parsedAllocation{}, appError(http.StatusBadRequest, pkg.CodeInvalidRequestBody, "invalid request body")
		}
		parsed[index] = id
	}
	return parsedAllocation{accountID: parsed[0], deviceID: parsed[1], peerDeviceID: parsed[2], requestID: parsed[3]}, nil
}

func validateTicketRequest(accountID, tunnelID, deviceID string) (uuid.UUID, uuid.UUID, uuid.UUID, error) {
	values := []string{accountID, tunnelID, deviceID}
	parsed := make([]uuid.UUID, len(values))
	for index, value := range values {
		id, err := uuid.Parse(value)
		if err != nil || id.Version() != 4 {
			return uuid.Nil, uuid.Nil, uuid.Nil, appError(http.StatusBadRequest, pkg.CodeInvalidRequestBody, "invalid request body")
		}
		parsed[index] = id
	}
	return parsed[0], parsed[1], parsed[2], nil
}

func requestHash(deviceID string, request AllocateRequest) []byte {
	device, _ := uuid.Parse(deviceID)
	peer, _ := uuid.Parse(request.PeerDeviceID)
	input := strings.Join([]string{device.String(), peer.String()}, "\n")
	digest := sha256.Sum256([]byte(input))
	return digest[:]
}

func remainingMilliseconds(deadline, now time.Time) int64 {
	if !deadline.After(now) {
		return 0
	}
	return deadline.Sub(now).Milliseconds()
}

func appError(status, code int, message string) *pkg.AppError {
	return pkg.NewAppError(status, code, message)
}

func rateLimited() *pkg.AppError {
	return appError(http.StatusTooManyRequests, pkg.CodeRateLimited, "rate limited")
}

type rateLimiter struct {
	mu          sync.Mutex
	history     map[string][]time.Time
	nextCleanup time.Time
}

func newRateLimiter() *rateLimiter {
	return &rateLimiter{history: make(map[string][]time.Time)}
}

func (r *rateLimiter) Allow(key string, limit int, window time.Duration, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	cutoff := now.Add(-window)
	if !now.Before(r.nextCleanup) {
		for key, entries := range r.history {
			if len(entries) == 0 || !entries[len(entries)-1].After(cutoff) {
				delete(r.history, key)
			}
		}
		r.nextCleanup = now.Add(window)
	}
	items := r.history[key]
	kept := items[:0]
	for _, item := range items {
		if item.After(cutoff) {
			kept = append(kept, item)
		}
	}
	if len(kept) >= limit {
		r.history[key] = kept
		return false
	}
	r.history[key] = append(kept, now)
	return true
}
