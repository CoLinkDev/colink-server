package node

import (
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"
)

const (
	KindTunnel    = "tunnel"
	StateActive   = "active"
	StateDraining = "draining"
	ProtocolV1    = "v1"

	HeartbeatInterval = 10 * time.Second
	HeartbeatTimeout  = 5 * time.Second
	UsageInterval     = 5 * time.Minute
)

type Location struct {
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
}

func (l Location) Valid() bool {
	return !math.IsNaN(l.Latitude) && !math.IsInf(l.Latitude, 0) && l.Latitude >= -90 && l.Latitude <= 90 &&
		!math.IsNaN(l.Longitude) && !math.IsInf(l.Longitude, 0) && l.Longitude >= -180 && l.Longitude <= 180
}

type Load struct {
	ActiveTunnels int64 `json:"activeTunnels"`
	EgressBPS     int64 `json:"egressBps"`
}

type HeartbeatRequest struct {
	NodeID             string    `json:"nodeId"`
	Kind               string    `json:"kind"`
	BaseURL            string    `json:"baseUrl"`
	Protocols          []string  `json:"protocols"`
	State              string    `json:"state"`
	BuildVersion       string    `json:"buildVersion"`
	KeysRevision       string    `json:"keysRevision"`
	MaxTunnels         int64     `json:"maxTunnels"`
	Location           *Location `json:"location,omitempty"`
	Load               Load      `json:"load"`
	CancelledTunnelIDs []string  `json:"cancelledTunnelIds,omitempty"`
}

type TunnelCancellation struct {
	TunnelID    string    `json:"tunnelId"`
	RetainUntil time.Time `json:"retainUntil"`
}

type HeartbeatResponse struct {
	Keys          map[string]string    `json:"keys"`
	KeysRevision  string               `json:"keysRevision"`
	Cancellations []TunnelCancellation `json:"cancellations,omitempty"`
}

type UsageEvent struct {
	NodeID              string     `json:"nodeId"`
	Type                string     `json:"type"`
	TunnelID            string     `json:"tid"`
	AccountID           string     `json:"sub"`
	StartedAt           *time.Time `json:"startedAt,omitempty"`
	EndedAt             *time.Time `json:"endedAt,omitempty"`
	BytesClientToServer int64      `json:"bytesClientToServer"`
	BytesServerToClient int64      `json:"bytesServerToClient"`
	CloseCode           int        `json:"closeCode,omitempty"`
}

func NormalizeBaseURL(raw string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf("invalid tunnel node base URL")
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = strings.ToLower(parsed.Host)
	if parsed.Host == "" || parsed.Opaque != "" || (parsed.Scheme != "ws" && parsed.Scheme != "wss") {
		return "", fmt.Errorf("invalid tunnel node base URL")
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.ForceQuery || parsed.RawPath != "" {
		return "", fmt.Errorf("invalid tunnel node base URL")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	parsed.RawPath = ""
	return parsed.String(), nil
}

func ProtocolURL(baseURL, protocol string) (string, error) {
	baseURL, err := NormalizeBaseURL(baseURL)
	if err != nil {
		return "", err
	}
	if protocol == "" || strings.ContainsAny(protocol, "/?#") {
		return "", fmt.Errorf("invalid tunnel node protocol")
	}
	return baseURL + "/tunnel/" + protocol, nil
}
