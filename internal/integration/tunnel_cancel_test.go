package integration_test

import (
	"net/http"
	"testing"
	"time"

	"colink-server/internal/model"
	"colink-server/internal/node"
	"colink-server/internal/pkg"
)

func TestTunnelCancelLifecycle(t *testing.T) {
	f := newTunnelApp(t)
	allocation := f.allocate(t)

	response := f.requestHTTP(http.MethodDelete, "/api/v1/tunnels/"+allocation.TunnelID, nil)
	decodeOK[any](t, response)

	_, err := f.coordinator.Ticket(f.account, allocation.TunnelID, f.request.PeerDeviceID)
	assertCode(t, err, pkg.CodeTicketExchangeClosed)
	_, err = f.coordinator.Allocate(f.account, f.deviceID, f.request)
	assertCode(t, err, pkg.CodeTicketExchangeClosed)

	pending, err := f.coordinator.PendingCancellations(f.heartbeat.NodeID)
	if err != nil || len(pending) != 1 || pending[0].TunnelID != allocation.TunnelID {
		t.Fatalf("pending cancellation: %+v %v", pending, err)
	}
	var record model.TunnelAllocation
	if err := f.db.First(&record, "tunnel_id = ?", allocation.TunnelID).Error; err != nil || record.ReleasedAt != nil {
		t.Fatalf("quota released before node acknowledgement: %+v %v", record, err)
	}
	if err := f.coordinator.AcknowledgeCancellations(f.heartbeat.NodeID, []string{allocation.TunnelID}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.First(&record, "tunnel_id = ?", allocation.TunnelID).Error; err != nil || record.ReleasedAt == nil {
		t.Fatalf("acknowledged cancellation not released: %+v %v", record, err)
	}
	response = f.requestHTTPAs(http.MethodDelete, "/api/v1/tunnels/"+allocation.TunnelID, nil, f.request.PeerDeviceID)
	decodeOK[any](t, response)
}

func TestTunnelCancelErrorsAndPairedRace(t *testing.T) {
	f := newTunnelApp(t)
	allocation := f.allocate(t)

	response := f.requestHTTP(http.MethodDelete, "/api/v1/tunnels/not-a-uuid", nil)
	expectErrorCode(t, response, http.StatusBadRequest, pkg.CodeInvalidRequestBody)

	start := time.Now().UTC()
	if err := f.coordinator.ApplyUsage(node.UsageEvent{NodeID: f.heartbeat.NodeID, Type: "started", TunnelID: allocation.TunnelID, AccountID: f.account, StartedAt: &start}); err != nil {
		t.Fatal(err)
	}
	response = f.requestHTTP(http.MethodDelete, "/api/v1/tunnels/"+allocation.TunnelID, nil)
	expectErrorCode(t, response, http.StatusConflict, pkg.CodeTunnelAlreadyPaired)
}
