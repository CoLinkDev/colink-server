package registry

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"colink-server/internal/model"
	"colink-server/internal/node"
)

const (
	HealthWindow     = 30 * time.Second
	NodeRowRetention = 24 * time.Hour
)

type Registry struct {
	db         *gorm.DB
	publicKeys map[string]ed25519.PublicKey
	signingKID string
	now        func() time.Time
	keyMu      sync.Mutex
	revision   uuid.UUID
}

func New(db *gorm.DB, privateKeys map[string]ed25519.PrivateKey, signingKID string) *Registry {
	publicKeys := make(map[string]ed25519.PublicKey, len(privateKeys))
	for kid, privateKey := range privateKeys {
		if len(privateKey) == ed25519.PrivateKeySize {
			publicKeys[kid] = append(ed25519.PublicKey(nil), privateKey.Public().(ed25519.PublicKey)...)
		}
	}
	return &Registry{db: db, publicKeys: publicKeys, signingKID: signingKID, now: time.Now}
}

func (r *Registry) SetClock(now func() time.Time) {
	if now != nil {
		r.now = now
	}
}

func (r *Registry) EnsureKeySet(ctx context.Context) (uuid.UUID, error) {
	r.keyMu.Lock()
	defer r.keyMu.Unlock()
	if r.revision != uuid.Nil {
		return r.revision, nil
	}
	if len(r.publicKeys) == 0 || r.signingKID == "" {
		return uuid.Nil, fmt.Errorf("tunnel signing key set is empty")
	}
	kids := make([]string, 0, len(r.publicKeys))
	for kid := range r.publicKeys {
		kids = append(kids, kid)
	}
	sort.Strings(kids)
	encoded := r.encodedKeys()

	var latest model.NodeKeySetRevision
	err := r.db.WithContext(ctx).Where("kind = ?", node.KindTunnel).Order("created_at DESC").First(&latest).Error
	if err == nil && maps.Equal(latest.PublicKeys, encoded) {
		r.revision = latest.Revision
		return latest.Revision, nil
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return uuid.Nil, err
	}
	revision := model.NodeKeySetRevision{Revision: uuid.New(), Kind: node.KindTunnel, Kids: pq.StringArray(kids), PublicKeys: encoded}
	if err := r.db.WithContext(ctx).Create(&revision).Error; err != nil {
		return uuid.Nil, err
	}
	r.revision = revision.Revision
	return revision.Revision, nil
}

func (r *Registry) Heartbeat(ctx context.Context, request node.HeartbeatRequest) (*node.HeartbeatResponse, error) {
	nodeID, baseURL, protocols, keysRevision, err := validateHeartbeat(request)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", node.ErrInvalidInput, err)
	}
	currentRevision, err := r.EnsureKeySet(ctx)
	if err != nil {
		return nil, err
	}
	now := r.now().UTC()
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var sameInstance model.Node
		findErr := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", nodeID).First(&sameInstance).Error
		if findErr != nil && !errors.Is(findErr, gorm.ErrRecordNotFound) {
			return findErr
		}
		if findErr == nil && !sameInstance.HeartbeatAt.After(now.Add(-HealthWindow)) {
			if err := releaseInstance(tx, sameInstance.ID, now); err != nil {
				return err
			}
		}

		var replaced []model.Node
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("base_url = ? AND id <> ?", baseURL, nodeID).Find(&replaced).Error; err != nil {
			return err
		}
		for _, previous := range replaced {
			if err := releaseInstance(tx, previous.ID, now); err != nil {
				return err
			}
		}
		if len(replaced) > 0 {
			ids := make([]uuid.UUID, 0, len(replaced))
			for _, previous := range replaced {
				ids = append(ids, previous.ID)
			}
			if err := tx.Delete(&model.Node{}, "id IN ?", ids).Error; err != nil {
				return err
			}
		}

		record := model.Node{
			ID: nodeID, Kind: request.Kind, BaseURL: baseURL, Protocols: pq.StringArray(protocols),
			State: request.State, BuildVersion: request.BuildVersion, KeysRevision: keysRevision,
			MaxTunnels: request.MaxTunnels, ActiveTunnels: request.Load.ActiveTunnels,
			EgressBPS: request.Load.EgressBPS, HeartbeatAt: now, UpdatedAt: now,
		}
		if request.Location != nil {
			latitude, longitude := request.Location.Latitude, request.Location.Longitude
			record.Latitude, record.Longitude = &latitude, &longitude
		}
		return tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "id"}},
			DoUpdates: clause.AssignmentColumns([]string{
				"kind", "base_url", "protocols", "state", "build_version", "keys_revision",
				"max_tunnels", "latitude", "longitude", "active_tunnels", "egress_bps", "heartbeat_at", "updated_at",
			}),
		}).Create(&record).Error
	})
	if err != nil {
		return nil, err
	}

	return &node.HeartbeatResponse{Keys: r.encodedKeys(), KeysRevision: currentRevision.String()}, nil
}

func validateHeartbeat(request node.HeartbeatRequest) (uuid.UUID, string, []string, *uuid.UUID, error) {
	nodeID, err := uuid.Parse(request.NodeID)
	if err != nil || nodeID.Version() != 4 || request.Kind != node.KindTunnel || request.BuildVersion == "" {
		return uuid.Nil, "", nil, nil, fmt.Errorf("invalid heartbeat identity")
	}
	if request.State != node.StateActive && request.State != node.StateDraining {
		return uuid.Nil, "", nil, nil, fmt.Errorf("invalid heartbeat state")
	}
	if request.Load.ActiveTunnels < 0 || request.Load.EgressBPS < 0 || request.MaxTunnels < 1 {
		return uuid.Nil, "", nil, nil, fmt.Errorf("invalid heartbeat capacity or load")
	}
	baseURL, err := node.NormalizeBaseURL(request.BaseURL)
	if err != nil {
		return uuid.Nil, "", nil, nil, err
	}
	if request.Location != nil && !request.Location.Valid() {
		return uuid.Nil, "", nil, nil, fmt.Errorf("invalid heartbeat location")
	}
	seen := make(map[string]struct{}, len(request.Protocols))
	protocols := make([]string, 0, len(request.Protocols))
	for _, protocol := range request.Protocols {
		if protocol == "" {
			return uuid.Nil, "", nil, nil, fmt.Errorf("invalid heartbeat protocols")
		}
		if _, err := node.ProtocolURL(baseURL, protocol); err != nil {
			return uuid.Nil, "", nil, nil, fmt.Errorf("invalid heartbeat protocols")
		}
		if _, exists := seen[protocol]; exists {
			continue
		}
		seen[protocol] = struct{}{}
		protocols = append(protocols, protocol)
	}
	if len(protocols) == 0 {
		return uuid.Nil, "", nil, nil, fmt.Errorf("invalid heartbeat protocols")
	}
	sort.Strings(protocols)
	var keysRevision *uuid.UUID
	if request.KeysRevision != "" {
		parsed, err := uuid.Parse(request.KeysRevision)
		if err != nil {
			return uuid.Nil, "", nil, nil, fmt.Errorf("invalid keysRevision")
		}
		keysRevision = &parsed
	}
	return nodeID, baseURL, protocols, keysRevision, nil
}

func (r *Registry) Candidates(ctx context.Context, kind, protocol string) ([]model.Node, error) {
	if kind != node.KindTunnel || protocol == "" || r.signingKID == "" {
		return nil, nil
	}
	cutoff := r.now().UTC().Add(-HealthWindow)
	var candidates []model.Node
	err := r.db.WithContext(ctx).Raw(`
		SELECT n.* FROM nodes n
		JOIN node_key_set_revisions r ON r.revision = n.keys_revision AND r.kind = n.kind
		WHERE n.kind = ? AND n.state = ? AND n.heartbeat_at > ?
		  AND n.active_tunnels < n.max_tunnels AND ? = ANY(n.protocols)
		  AND ? = ANY(r.kids) AND r.public_keys ->> ? = ?
		ORDER BY n.active_tunnels ASC, n.id ASC`,
		kind, node.StateActive, cutoff, protocol, r.signingKID, r.signingKID, base64.StdEncoding.EncodeToString(r.publicKeys[r.signingKID]),
	).Scan(&candidates).Error
	return candidates, err
}

func (r *Registry) IsEligibleInstance(ctx context.Context, nodeID uuid.UUID, protocol string) (bool, error) {
	// Capacity gates new allocations, never tickets for an existing allocation.
	var count int64
	err := r.db.WithContext(ctx).Table("nodes AS n").
		Joins("JOIN node_key_set_revisions r ON r.revision = n.keys_revision AND r.kind = n.kind").
		Where("n.id = ? AND n.kind = ? AND n.state = ? AND n.heartbeat_at > ? AND ? = ANY(n.protocols) AND ? = ANY(r.kids) AND r.public_keys ->> ? = ?",
			nodeID, node.KindTunnel, node.StateActive, r.now().UTC().Add(-HealthWindow), protocol, r.signingKID, r.signingKID, base64.StdEncoding.EncodeToString(r.publicKeys[r.signingKID])).
		Count(&count).Error
	return count == 1, err
}

// AllHealthyHaveKey is the barrier used before switching the signing key.
func (r *Registry) AllHealthyHaveKey(ctx context.Context, kid string) (bool, error) {
	key, ok := r.publicKeys[kid]
	if !ok {
		return false, nil
	}
	var missing int64
	err := r.db.WithContext(ctx).Raw(`SELECT count(*) FROM nodes n
		LEFT JOIN node_key_set_revisions r ON r.revision = n.keys_revision AND r.kind = n.kind
		WHERE n.kind = ? AND n.heartbeat_at > ? AND (r.revision IS NULL OR r.public_keys ->> ? IS DISTINCT FROM ?)`,
		node.KindTunnel, r.now().UTC().Add(-HealthWindow), kid, base64.StdEncoding.EncodeToString(key)).Scan(&missing).Error
	return missing == 0, err
}

func (r *Registry) ReleaseUnhealthy(ctx context.Context) (int64, error) {
	now := r.now().UTC()
	cutoff := now.Add(-HealthWindow)
	result := r.db.WithContext(ctx).Exec(`
		UPDATE tunnel_allocations a
		SET released_at = ?, updated_at = ?
		FROM nodes n
		WHERE a.node_id = n.id
		  AND a.ended_at IS NULL AND a.released_at IS NULL
		  AND n.heartbeat_at <= ?`, now, now, cutoff)
	return result.RowsAffected, result.Error
}

func (r *Registry) CleanupUnhealthy(ctx context.Context) (int64, error) {
	result := r.db.WithContext(ctx).Where("heartbeat_at <= ?", r.now().UTC().Add(-NodeRowRetention)).Delete(&model.Node{})
	return result.RowsAffected, result.Error
}

func releaseInstance(tx *gorm.DB, nodeID uuid.UUID, now time.Time) error {
	return tx.Model(&model.TunnelAllocation{}).
		Where("node_id = ? AND ended_at IS NULL AND released_at IS NULL", nodeID).
		Updates(map[string]any{"released_at": now, "updated_at": now}).Error
}

func (r *Registry) Node(ctx context.Context, nodeID uuid.UUID) (*model.Node, error) {
	var record model.Node
	if err := r.db.WithContext(ctx).Where("id = ?", nodeID).First(&record).Error; err != nil {
		return nil, err
	}
	return &record, nil
}

func (r *Registry) encodedKeys() map[string]string {
	encoded := make(map[string]string, len(r.publicKeys))
	for kid, key := range r.publicKeys {
		encoded[kid] = base64.StdEncoding.EncodeToString(key)
	}
	return encoded
}
