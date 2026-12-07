package integration_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"colink-server/internal/model"
	"colink-server/internal/node"
	"colink-server/internal/pkg"
)

func TestExpiredReleasedAllocationReturnsExchangeClosed(t *testing.T) {
	f := newTunnelApp(t)
	allocation := f.allocate(t)
	releasedAt := time.Now().UTC()
	if err := f.db.Model(&model.TunnelAllocation{}).Where("tunnel_id = ?", allocation.TunnelID).Update("released_at", releasedAt).Error; err != nil {
		t.Fatal(err)
	}
	exchangeUntil := f.exchangeUntil(t, allocation.TunnelID)
	f.coordinator.SetClock(func() time.Time { return exchangeUntil })
	for _, device := range []string{f.deviceID, f.request.PeerDeviceID} {
		_, err := f.coordinator.Ticket(f.account, allocation.TunnelID, device)
		assertCode(t, err, pkg.CodeTicketExchangeClosed)
	}
	_, err := f.coordinator.Allocate(f.account, f.deviceID, f.request)
	assertCode(t, err, pkg.CodeTicketExchangeClosed)
}

func TestReleasedAllocationCannotIssueTicketsAfterSameInstanceRecovers(t *testing.T) {
	for _, maintenance := range []bool{false, true} {
		name := "heartbeat-releases-instance"
		if maintenance {
			name = "maintenance-releases-instance"
		}
		t.Run(name, func(t *testing.T) {
			f := newTunnelApp(t)
			a := f.allocate(t)
			future := time.Now().UTC().Add(31 * time.Second)
			f.registry.SetClock(func() time.Time { return future })
			if maintenance {
				n, err := f.registry.ReleaseUnhealthy(context.Background())
				if err != nil || n != 1 {
					t.Fatalf("release: %d %v", n, err)
				}
			}
			f.beat(t)
			eligible, err := f.registry.IsEligibleInstance(context.Background(), uuid.MustParse(f.heartbeat.NodeID), node.ProtocolV1)
			if err != nil || !eligible {
				t.Fatalf("recovered instance is not eligible: %v", err)
			}
			var allocation model.TunnelAllocation
			if err := f.db.First(&allocation, "tunnel_id = ?", a.TunnelID).Error; err != nil {
				t.Fatal(err)
			}
			if allocation.ReleasedAt == nil {
				t.Fatal("allocation was not released")
			}
			for _, device := range []string{f.deviceID, f.request.PeerDeviceID} {
				expectErrorCode(t, f.requestHTTPAs(http.MethodPost, "/api/v1/tunnels/"+a.TunnelID+"/tickets", nil, device), http.StatusServiceUnavailable, pkg.CodeTunnelNodeUnavailable)
			}
			expectErrorCode(t, f.requestHTTP(http.MethodPost, "/api/v1/tunnels", f.request), http.StatusServiceUnavailable, pkg.CodeTunnelNodeUnavailable)
		})
	}
}
