package model

import (
	"time"

	"github.com/google/uuid"
)

// DeviceRequestNonce records a successfully verified signed request nonce.
// The composite primary key makes replay rejection atomic across server instances.
type DeviceRequestNonce struct {
	DeviceID  uuid.UUID `gorm:"type:uuid;primaryKey"`
	Nonce     []byte    `gorm:"type:bytea;primaryKey"`
	ExpiresAt time.Time `gorm:"type:timestamptz;not null;index"`
	CreatedAt time.Time `gorm:"type:timestamptz;not null;default:now()"`
}
