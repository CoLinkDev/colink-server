package coordinator

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"colink-server/internal/model"
	"colink-server/internal/node"
	"colink-server/internal/tunnel/token"
)

func (c *Coordinator) ApplyUsage(event node.UsageEvent) error {
	tunnelID, accountID, nodeID, err := validateUsageEvent(event)
	if err != nil {
		return fmt.Errorf("%w: %v", node.ErrInvalidInput, err)
	}
	now := c.now().UTC()
	return c.db.Transaction(func(tx *gorm.DB) error {
		var allocation model.TunnelAllocation
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("tunnel_id = ?", tunnelID).First(&allocation).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return node.ErrUnknownTunnel
			}
			return err
		}
		if allocation.NodeID != nodeID || allocation.AccountID != accountID {
			return node.ErrAllocationMismatch
		}
		if allocation.EndedAt != nil {
			return nil
		}

		clientBytes := maximum(allocation.BytesClientToServer, event.BytesClientToServer)
		serverBytes := maximum(allocation.BytesServerToClient, event.BytesServerToClient)
		delta := clientBytes - allocation.BytesClientToServer + serverBytes - allocation.BytesServerToClient
		if delta > 0 {
			usageDate := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
			if err := tx.Exec(`
				INSERT INTO tunnel_daily_usage (account_id, usage_date, bytes, updated_at)
				VALUES (?, ?, ?, ?)
				ON CONFLICT (account_id, usage_date) DO UPDATE
				SET bytes = tunnel_daily_usage.bytes + EXCLUDED.bytes, updated_at = EXCLUDED.updated_at`,
				allocation.AccountID, usageDate, delta, now,
			).Error; err != nil {
				return err
			}
		}

		updates := map[string]any{
			"bytes_client_to_server": clientBytes,
			"bytes_server_to_client": serverBytes,
			"updated_at":             now,
		}
		startedAt := allocation.StartedAt
		if startedAt == nil && event.StartedAt != nil {
			value := event.StartedAt.UTC()
			startedAt = &value
			updates["started_at"] = value
		}
		if allocation.ReleasedAt != nil && c.isCurrentNode(tx, nodeID) {
			updates["released_at"] = nil
		}
		if event.Type == "ended" {
			endedAt := now
			if event.EndedAt != nil {
				endedAt = event.EndedAt.UTC()
			}
			updates["ended_at"] = endedAt
			updates["close_code"] = event.CloseCode
		}
		if err := tx.Model(&allocation).Updates(updates).Error; err != nil {
			return err
		}

		usage := model.TunnelUsageRecord{
			TunnelID: allocation.TunnelID, AccountID: allocation.AccountID,
			NodeID: nodeID, StartedAt: startedAt, BytesClientToServer: clientBytes,
			BytesServerToClient: serverBytes, UpdatedAt: now,
		}
		if event.Type == "ended" {
			endedAt := now
			if event.EndedAt != nil {
				endedAt = event.EndedAt.UTC()
			}
			usage.EndedAt = &endedAt
			usage.CloseCode = &event.CloseCode
		}
		return tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "tunnel_id"}},
			DoUpdates: clause.Assignments(map[string]any{
				"started_at": startedAt, "ended_at": usage.EndedAt, "close_code": usage.CloseCode,
				"bytes_client_to_server": clientBytes, "bytes_server_to_client": serverBytes, "updated_at": now,
			}),
		}).Create(&usage).Error
	})
}

func (c *Coordinator) isCurrentNode(tx *gorm.DB, nodeID uuid.UUID) bool {
	var count int64
	return tx.Model(&model.Node{}).Where("id = ?", nodeID).Count(&count).Error == nil && count == 1
}

func (c *Coordinator) ReleaseExpired() (int64, error) {
	now := c.now().UTC()
	cancelledCutoff := now.Add(-c.config.TicketTTL - token.ClockSkew - token.RetentionMargin)
	result := c.db.Model(&model.TunnelAllocation{}).
		Where("released_at IS NULL AND started_at IS NULL AND cancelled_at IS NOT NULL AND exchange_until <= ?", cancelledCutoff).
		Updates(map[string]any{"released_at": now, "updated_at": now})
	if result.Error != nil {
		return 0, result.Error
	}
	released := result.RowsAffected
	neverPairedCutoff := now.Add(-c.config.TicketTTL - token.ClockSkew - c.config.PairingTimeout - token.RetentionMargin)
	result = c.db.Model(&model.TunnelAllocation{}).
		Where("ended_at IS NULL AND released_at IS NULL AND started_at IS NULL AND cancelled_at IS NULL AND exchange_until <= ?", neverPairedCutoff).
		Updates(map[string]any{"released_at": now, "updated_at": now})
	if result.Error != nil {
		return 0, result.Error
	}
	released += result.RowsAffected
	pairedCutoff := now.Add(-c.config.MaxDuration - token.RetentionMargin)
	result = c.db.Model(&model.TunnelAllocation{}).
		Where("ended_at IS NULL AND released_at IS NULL AND started_at IS NOT NULL AND started_at <= ?", pairedCutoff).
		Updates(map[string]any{"released_at": now, "updated_at": now})
	return released + result.RowsAffected, result.Error
}

func (c *Coordinator) RunMaintenance(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_, _ = c.ReleaseExpired()
			_ = c.db.Where("expires_at <= ?", c.now().UTC()).Delete(&model.DeviceRequestNonce{}).Error
			_, _ = c.registry.ReleaseUnhealthy(ctx)
			_, _ = c.registry.CleanupUnhealthy(ctx)
		}
	}
}

func validateUsageEvent(event node.UsageEvent) (uuid.UUID, uuid.UUID, uuid.UUID, error) {
	if event.Type != "started" && event.Type != "usage" && event.Type != "ended" {
		return uuid.Nil, uuid.Nil, uuid.Nil, fmt.Errorf("invalid usage event type")
	}
	if event.NodeID == "" || event.BytesClientToServer < 0 || event.BytesServerToClient < 0 {
		return uuid.Nil, uuid.Nil, uuid.Nil, fmt.Errorf("invalid usage event")
	}
	values := []string{event.TunnelID, event.AccountID, event.NodeID}
	parsed := make([]uuid.UUID, len(values))
	for index, value := range values {
		id, err := uuid.Parse(value)
		if err != nil {
			return uuid.Nil, uuid.Nil, uuid.Nil, fmt.Errorf("invalid usage event UUID")
		}
		parsed[index] = id
	}
	if event.Type == "started" && event.StartedAt == nil {
		return uuid.Nil, uuid.Nil, uuid.Nil, errors.New("started event requires startedAt")
	}
	if event.Type == "ended" && event.EndedAt == nil {
		return uuid.Nil, uuid.Nil, uuid.Nil, errors.New("ended event requires endedAt")
	}
	return parsed[0], parsed[1], parsed[2], nil
}

func maximum(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
