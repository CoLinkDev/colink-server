package integration_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"colink-server/internal/handler"
	"colink-server/internal/model"
	"colink-server/internal/node"
	"colink-server/internal/node/registry"
	"colink-server/internal/tunnel/coordinator"
)

func TestTunnelRotationKeepsConfirmedCurrentKeyEligible(t *testing.T) {
	f := newTunnelApp(t)
	_, next, _ := ed25519.GenerateKey(nil)
	both := map[string]ed25519.PrivateKey{"key": f.private, "next": next}
	rotating := registry.New(f.db, both, "key")
	ready, err := rotating.AllHealthyHaveKey(context.Background(), "next")
	if err != nil || ready {
		t.Fatal("new key incorrectly confirmed")
	}
	response, err := rotating.Heartbeat(context.Background(), f.heartbeat)
	if err != nil {
		t.Fatal(err)
	}
	f.heartbeat.KeysRevision = response.KeysRevision
	if _, err = rotating.Heartbeat(context.Background(), f.heartbeat); err != nil {
		t.Fatal(err)
	}
	ready, err = rotating.AllHealthyHaveKey(context.Background(), "next")
	if err != nil || !ready {
		t.Fatal("key not confirmed", err)
	}
	retired := registry.New(f.db, map[string]ed25519.PrivateKey{"next": next}, "next")
	if _, err = retired.EnsureKeySet(context.Background()); err != nil {
		t.Fatal(err)
	}
	candidates, err := retired.Candidates(context.Background(), node.KindTunnel, node.ProtocolV1)
	if err != nil || len(candidates) != 1 {
		t.Fatal("removing old key incorrectly required exact revision", err)
	}
}
func TestTunnelQuotaRateLimitsAndCrossAccount(t *testing.T) {
	f := newTunnelApp(t)
	a := f.allocate(t)
	cfg := f.cfg.Tunnel
	cfg.TicketDeviceRateLimit = 1
	coord, _ := coordinator.New(f.db, f.registry, cfg)
	if _, err := coord.Ticket(f.account, a.TunnelID, f.deviceID); err != nil {
		t.Fatal(err)
	}
	_, err := coord.Ticket(f.account, uuid.NewString(), f.deviceID)
	assertCode(t, err, 3001)
	cfg.TicketDeviceRateLimit = 60
	cfg.TicketTunnelRateLimit = 1
	coord, _ = coordinator.New(f.db, f.registry, cfg)
	if _, err = coord.Ticket(f.account, a.TunnelID, f.deviceID); err != nil {
		t.Fatal(err)
	}
	_, err = coord.Ticket(f.account, a.TunnelID, f.request.PeerDeviceID)
	assertCode(t, err, 3001)
	cfg = f.cfg.Tunnel
	cfg.AllocationRateLimit = 1
	coord, _ = coordinator.New(f.db, f.registry, cfg)
	if _, err = coord.Allocate(f.account, f.deviceID, f.request); err != nil {
		t.Fatal(err)
	}
	_, err = coord.Allocate(f.account, f.deviceID, f.request)
	assertCode(t, err, 3001)
	other := model.User{ID: uuid.New(), Email: uuid.NewString() + "@example.test", Username: uuid.NewString(), PasswordHash: "test"}
	f.db.Create(&other)
	device := model.Device{ID: uuid.New(), UserID: other.ID, Name: "other", Type: "linux", PublicKey: "test"}
	f.db.Create(&device)
	request := f.request
	request.PeerDeviceID = device.ID.String()
	_, err = f.coordinator.Allocate(f.account, f.deviceID, request)
	assertCode(t, err, 2010)
	_, err = f.coordinator.Ticket(other.ID.String(), a.TunnelID, device.ID.String())
	assertCode(t, err, 7004)
	cfg = f.cfg.Tunnel
	cfg.DailyBytesLimit = 1
	coord, _ = coordinator.New(f.db, f.registry, cfg)
	if err = f.db.Create(&model.TunnelDailyUsage{AccountID: uuid.MustParse(f.account), UsageDate: time.Now().UTC().Truncate(24 * time.Hour), Bytes: 1}).Error; err != nil {
		t.Fatal(err)
	}
	request = f.request
	request.RequestID = uuid.NewString()
	_, err = coord.Allocate(f.account, f.deviceID, request)
	assertCode(t, err, 7007)
}
func TestTunnelAuthenticatedInternalEndpoints(t *testing.T) {
	f := newTunnelApp(t)
	internal := httptest.NewServer(handler.NewInternalRouter(zap.NewNop(), f.registry, "node-secret", f.coordinator))
	defer internal.Close()
	payload, _ := json.Marshal(f.heartbeat)
	for _, credential := range []string{"", "wrong", "node-secret"} {
		req, _ := http.NewRequest("POST", internal.URL+"/internal/nodes/v1/heartbeat", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		if credential != "" {
			req.Header.Set("Authorization", "Bearer "+credential)
		}
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		want := 401
		if credential == "node-secret" {
			want = 200
		}
		if response.StatusCode != want {
			t.Fatalf("want %d got %d", want, response.StatusCode)
		}
	}
	response := f.requestHTTP("GET", "/api/v1/tunnels/availability", nil)
	if response.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("availability is cacheable")
	}
	response.Body.Close()
}
