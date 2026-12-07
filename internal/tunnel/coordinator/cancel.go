package coordinator

import (
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"colink-server/internal/model"
	"colink-server/internal/node"
	"colink-server/internal/pkg"
	"colink-server/internal/tunnel/token"
)

func (c *Coordinator) Cancel(accountID, tunnelID, deviceID string) error {
	accountUUID, tunnelUUID, deviceUUID, err := validateTicketRequest(accountID, tunnelID, deviceID)
	if err != nil {
		return err
	}
	if err := c.ensureOwnedDevice(accountUUID, deviceUUID); err != nil {
		return err
	}
	now := c.now().UTC()
	if !c.rates.Allow("cancel-device:"+deviceUUID.String(), c.config.TicketDeviceRateLimit, time.Minute, now) {
		return rateLimited()
	}
	return c.db.Transaction(func(tx *gorm.DB) error {
		var allocation model.TunnelAllocation
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("account_id = ? AND tunnel_id = ?", accountUUID, tunnelUUID).First(&allocation).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return appError(http.StatusNotFound, pkg.CodeTunnelNotFound, "tunnel not found")
			}
			return pkg.InternalError(err)
		}
		if allocation.RequesterDeviceID != deviceUUID && allocation.PeerDeviceID != deviceUUID {
			return appError(http.StatusNotFound, pkg.CodeTunnelNotFound, "tunnel not found")
		}
		if allocation.StartedAt != nil {
			return appError(http.StatusConflict, pkg.CodeTunnelAlreadyPaired, "tunnel already paired")
		}
		if allocation.CancelledAt != nil || allocation.ReleasedAt != nil {
			return nil
		}
		return tx.Model(&allocation).Updates(map[string]any{"cancelled_at": now, "updated_at": now}).Error
	})
}

func (c *Coordinator) PendingCancellations(nodeID string) ([]node.TunnelCancellation, error) {
	parsed, err := uuid.Parse(nodeID)
	if err != nil || parsed.Version() != 4 {
		return nil, node.ErrInvalidInput
	}
	var allocations []model.TunnelAllocation
	if err := c.db.Where("node_id = ? AND cancelled_at IS NOT NULL AND released_at IS NULL", parsed).Find(&allocations).Error; err != nil {
		return nil, err
	}
	result := make([]node.TunnelCancellation, 0, len(allocations))
	for _, allocation := range allocations {
		result = append(result, node.TunnelCancellation{
			TunnelID:    allocation.TunnelID.String(),
			RetainUntil: allocation.ExchangeUntil.Add(c.config.TicketTTL + token.ClockSkew + token.RetentionMargin),
		})
	}
	return result, nil
}

func (c *Coordinator) AcknowledgeCancellations(nodeID string, tunnelIDs []string) error {
	if len(tunnelIDs) == 0 {
		return nil
	}
	parsedNode, err := uuid.Parse(nodeID)
	if err != nil || parsedNode.Version() != 4 {
		return node.ErrInvalidInput
	}
	ids := make([]uuid.UUID, 0, len(tunnelIDs))
	for _, value := range tunnelIDs {
		id, err := uuid.Parse(value)
		if err != nil || id.Version() != 4 {
			return node.ErrInvalidInput
		}
		ids = append(ids, id)
	}
	now := c.now().UTC()
	return c.db.Model(&model.TunnelAllocation{}).
		Where("node_id = ? AND tunnel_id IN ? AND cancelled_at IS NOT NULL AND released_at IS NULL", parsedNode, ids).
		Updates(map[string]any{"released_at": now, "updated_at": now}).Error
}
