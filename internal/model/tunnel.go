package model

import (
	"time"

	"github.com/google/uuid"
)

type TunnelAllocation struct {
	TunnelID            uuid.UUID  `gorm:"type:uuid;primaryKey"`
	AccountID           uuid.UUID  `gorm:"type:uuid;not null"`
	RequestID           uuid.UUID  `gorm:"type:uuid;not null"`
	RequestHash         []byte     `gorm:"type:bytea;not null"`
	RequesterDeviceID   uuid.UUID  `gorm:"type:uuid;not null"`
	PeerDeviceID        uuid.UUID  `gorm:"type:uuid;not null"`
	NodeID              uuid.UUID  `gorm:"type:uuid;not null"`
	NodeURL             string     `gorm:"type:text;not null"`
	ExchangeUntil       time.Time  `gorm:"type:timestamptz;not null"`
	CancelledAt         *time.Time `gorm:"type:timestamptz"`
	StartedAt           *time.Time `gorm:"type:timestamptz"`
	EndedAt             *time.Time `gorm:"type:timestamptz"`
	ReleasedAt          *time.Time `gorm:"type:timestamptz"`
	CloseCode           *int       `gorm:"type:integer"`
	BytesClientToServer int64      `gorm:"not null;default:0"`
	BytesServerToClient int64      `gorm:"not null;default:0"`
	CreatedAt           time.Time  `gorm:"type:timestamptz;not null;default:now()"`
	UpdatedAt           time.Time  `gorm:"type:timestamptz;not null;default:now()"`
}

type TunnelUsageRecord struct {
	TunnelID            uuid.UUID  `gorm:"type:uuid;primaryKey"`
	AccountID           uuid.UUID  `gorm:"type:uuid;not null"`
	NodeID              uuid.UUID  `gorm:"type:uuid;not null"`
	StartedAt           *time.Time `gorm:"type:timestamptz"`
	EndedAt             *time.Time `gorm:"type:timestamptz"`
	CloseCode           *int       `gorm:"type:integer"`
	BytesClientToServer int64      `gorm:"not null;default:0"`
	BytesServerToClient int64      `gorm:"not null;default:0"`
	UpdatedAt           time.Time  `gorm:"type:timestamptz;not null;default:now()"`
}

type TunnelDailyUsage struct {
	AccountID uuid.UUID `gorm:"type:uuid;primaryKey"`
	UsageDate time.Time `gorm:"type:date;primaryKey"`
	Bytes     int64     `gorm:"not null;default:0"`
	UpdatedAt time.Time `gorm:"type:timestamptz;not null;default:now()"`
}

func (TunnelDailyUsage) TableName() string { return "tunnel_daily_usage" }
