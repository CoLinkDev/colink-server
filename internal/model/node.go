package model

import (
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

type Node struct {
	ID            uuid.UUID      `gorm:"type:uuid;primaryKey"`
	Kind          string         `gorm:"size:32;not null"`
	BaseURL       string         `gorm:"type:text;not null"`
	Protocols     pq.StringArray `gorm:"type:text[];not null"`
	State         string         `gorm:"size:16;not null"`
	BuildVersion  string         `gorm:"size:128;not null"`
	KeysRevision  *uuid.UUID     `gorm:"type:uuid"`
	MaxTunnels    int64          `gorm:"not null"`
	Latitude      *float64       `gorm:"type:double precision"`
	Longitude     *float64       `gorm:"type:double precision"`
	ActiveTunnels int64          `gorm:"not null;default:0"`
	EgressBPS     int64          `gorm:"not null;default:0"`
	HeartbeatAt   time.Time      `gorm:"type:timestamptz;not null"`
	CreatedAt     time.Time      `gorm:"type:timestamptz;not null;default:now()"`
	UpdatedAt     time.Time      `gorm:"type:timestamptz;not null;default:now()"`
}

type NodeKeySetRevision struct {
	Revision   uuid.UUID         `gorm:"type:uuid;primaryKey"`
	Kind       string            `gorm:"size:32;not null"`
	Kids       pq.StringArray    `gorm:"type:text[];not null"`
	PublicKeys map[string]string `gorm:"serializer:json;type:jsonb;not null"`
	CreatedAt  time.Time         `gorm:"type:timestamptz;not null;default:now()"`
}
