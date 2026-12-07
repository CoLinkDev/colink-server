package integration_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"colink-server/internal/config"
	"colink-server/internal/handler"
	"colink-server/internal/model"
	"colink-server/internal/node"
	"colink-server/internal/node/registry"
	"colink-server/internal/pkg"
	"colink-server/internal/tunnel/coordinator"
)

type tunnelApp struct {
	*testApp
	registry    *registry.Registry
	coordinator *coordinator.Coordinator
	account     string
	auth        string
	request     coordinator.AllocateRequest
	deviceID    string
	deviceKeys  map[string]ed25519.PrivateKey
	heartbeat   node.HeartbeatRequest
	private     ed25519.PrivateKey
}

func newTunnelApp(t *testing.T) *tunnelApp {
	t.Helper()
	app := newTestApp(t, time.Second)
	app.server.Close()
	_, private, _ := ed25519.GenerateKey(nil)
	app.cfg.Tunnel = config.TunnelConfig{Enabled: true, SigningKeys: map[string]ed25519.PrivateKey{"key": private}, SigningKID: "key", ExchangeWindow: 120 * time.Second, TicketTTL: 30 * time.Second, MaxDuration: 6 * time.Hour, IdleTimeout: 120 * time.Second, PairingTimeout: 30 * time.Second, StallTimeout: 60 * time.Second, ConcurrentLimit: 10, AllocationRateLimit: 30, TicketDeviceRateLimit: 60, TicketTunnelRateLimit: 60}
	reg := registry.New(app.db, app.cfg.Tunnel.SigningKeys, "key")
	coord, err := coordinator.New(app.db, reg, app.cfg.Tunnel)
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	user := model.User{ID: id, Email: id.String() + "@example.test", Username: id.String(), PasswordHash: "test-only"}
	if err := app.db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	a, b := uuid.New(), uuid.New()
	deviceKeys := make(map[string]ed25519.PrivateKey, 2)
	for _, device := range []uuid.UUID{a, b} {
		publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		deviceKeys[device.String()] = privateKey
		if err := app.db.Create(&model.Device{ID: device, UserID: id, Name: "test", Type: "linux", PublicKey: base64.StdEncoding.EncodeToString(publicKey)}).Error; err != nil {
			t.Fatal(err)
		}
	}
	auth, err := pkg.GenerateAccessToken(app.cfg.JWT.Secret, id.String(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	f := &tunnelApp{testApp: app, registry: reg, coordinator: coord, account: id.String(), auth: bearer(auth), private: private,
		request: coordinator.AllocateRequest{PeerDeviceID: b.String(), RequestID: uuid.NewString()}, deviceID: a.String(), deviceKeys: deviceKeys,
		heartbeat: node.HeartbeatRequest{NodeID: uuid.NewString(), Kind: node.KindTunnel, BaseURL: "ws://localhost", Protocols: []string{node.ProtocolV1}, State: node.StateActive, BuildVersion: "test", MaxTunnels: 1000}}
	f.beat(t)
	app.server = httptest.NewServer(handler.NewMainRouter(app.cfg, app.db, zap.NewNop(), coord))
	t.Cleanup(app.close)
	return f
}
func (f *tunnelApp) beat(t *testing.T) {
	t.Helper()
	response, err := f.registry.Heartbeat(context.Background(), f.heartbeat)
	if err != nil {
		t.Fatal(err)
	}
	f.heartbeat.KeysRevision = response.KeysRevision
	if _, err = f.registry.Heartbeat(context.Background(), f.heartbeat); err != nil {
		t.Fatal(err)
	}
}
func (f *tunnelApp) allocate(t *testing.T) *coordinator.AllocationResult {
	t.Helper()
	r, err := f.coordinator.Allocate(f.account, f.deviceID, f.request)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
func assertCode(t *testing.T, err error, want int) {
	t.Helper()
	var appErr *pkg.AppError
	if !errors.As(err, &appErr) || appErr.Code != want {
		t.Fatalf("want %d got %v", want, err)
	}
}

func TestTunnelInvalidFieldsUseGlobalRequestBodyCode(t *testing.T) {
	f := newTunnelApp(t)
	invalidAllocation := f.request
	invalidAllocation.RequestID = "invalid"
	expectErrorCode(t, f.requestHTTP(http.MethodPost, "/api/v1/tunnels", invalidAllocation), http.StatusBadRequest, pkg.CodeInvalidRequestBody)

	allocation := f.allocate(t)
	for _, test := range []struct {
		path string
		body map[string]string
	}{
		{path: "/api/v1/tunnels/not-a-uuid/tickets", body: nil},
		{path: "/api/v1/tunnels/" + allocation.TunnelID + "/tickets", body: map[string]string{"deviceId": "not-a-uuid"}},
		{path: "/api/v1/tunnels/" + allocation.TunnelID + "/tickets", body: map[string]string{}},
	} {
		expectErrorCode(t, f.requestHTTP(http.MethodPost, test.path, test.body), http.StatusBadRequest, pkg.CodeInvalidRequestBody)
	}
}

func TestTunnelRESTAndIdempotency(t *testing.T) {
	f := newTunnelApp(t)
	available := decodeOK[coordinator.AvailabilityResult](t, f.requestHTTP("GET", "/api/v1/tunnels/availability", nil))
	if !available.Available {
		t.Fatal("unavailable")
	}
	a := decodeOK[coordinator.AllocationResult](t, f.requestHTTP("POST", "/api/v1/tunnels", f.request))
	responseTime := time.Now().UTC().Add(1500 * time.Millisecond)
	f.coordinator.SetClock(func() time.Time { return responseTime })
	b := decodeOK[coordinator.AllocationResult](t, f.requestHTTP("POST", "/api/v1/tunnels", f.request))
	if a.TunnelID != b.TunnelID || a.Ticket == b.Ticket || b.ExchangeExpiresInMS >= a.ExchangeExpiresInMS {
		t.Fatal("retry was not idempotent with a fresh ticket and decreasing exchange deadline")
	}
	peer := decodeOK[coordinator.TicketResult](t, f.requestHTTPAs("POST", "/api/v1/tunnels/"+a.TunnelID+"/tickets", nil, f.request.PeerDeviceID))
	if peer.TunnelID != a.TunnelID || peer.NodeURL != a.NodeURL || peer.ExchangeExpiresInMS <= 0 || peer.Ticket == "" {
		t.Fatal("wrong ticket response")
	}
	otherPeer := model.Device{ID: uuid.New(), UserID: uuid.MustParse(f.account), Name: "other peer", Type: "linux", PublicKey: "test"}
	if err := f.db.Create(&otherPeer).Error; err != nil {
		t.Fatal(err)
	}
	request := f.request
	request.PeerDeviceID = otherPeer.ID.String()
	_, err := f.coordinator.Allocate(f.account, f.deviceID, request)
	assertCode(t, err, 7008)
	_, err = f.coordinator.Ticket(f.account, a.TunnelID, f.deviceID)
	if err != nil {
		t.Fatal(err)
	}
	exchangeUntil := f.exchangeUntil(t, a.TunnelID)
	f.coordinator.SetClock(func() time.Time { return exchangeUntil })
	_, err = f.coordinator.Ticket(f.account, a.TunnelID, f.deviceID)
	assertCode(t, err, 7005)
	_, err = f.coordinator.Allocate(f.account, f.deviceID, f.request)
	assertCode(t, err, 7005)
}

func (f *tunnelApp) exchangeUntil(t *testing.T, tunnelID string) time.Time {
	t.Helper()
	var allocation model.TunnelAllocation
	if err := f.db.First(&allocation, "tunnel_id = ?", tunnelID).Error; err != nil {
		t.Fatal(err)
	}
	return allocation.ExchangeUntil
}

func (f *tunnelApp) requestHTTP(method, path string, body any) *http.Response {
	return f.requestHTTPAs(method, path, body, f.deviceID)
}

func (f *tunnelApp) requestHTTPAs(method, path string, body any, deviceID string) *http.Response {
	req := f.signedRequest(method, path, body, deviceID)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		panic(err)
	}
	return resp
}

func (f *tunnelApp) signedRequest(method, path string, body any, deviceID string) *http.Request {
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			panic(err)
		}
	}
	req, err := http.NewRequest(method, f.server.URL+path, bytes.NewReader(payload))
	if err != nil {
		panic(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", f.auth)
	privateKey := f.deviceKeys[deviceID]
	publicKey := privateKey.Public().(ed25519.PublicKey)
	fingerprint := sha256.Sum256(publicKey)
	keyID := "sha256:" + hex.EncodeToString(fingerprint[:])
	timestamp := strconv.FormatInt(time.Now().UnixMilli(), 10)
	nonceBytes := make([]byte, 16)
	if _, err := rand.Read(nonceBytes); err != nil {
		panic(err)
	}
	nonce := base64.RawURLEncoding.EncodeToString(nonceBytes)
	bodyHash := sha256.Sum256(payload)
	target := req.URL.RequestURI()
	input := strings.Join([]string{"colink-device-request-v1", method, target, f.account, deviceID, timestamp, nonce, keyID, hex.EncodeToString(bodyHash[:])}, "\n")
	req.Header.Set("CoLink-Device-Id", deviceID)
	req.Header.Set("CoLink-Timestamp", timestamp)
	req.Header.Set("CoLink-Nonce", nonce)
	req.Header.Set("CoLink-Key-Id", keyID)
	req.Header.Set("CoLink-Signature", base64.RawURLEncoding.EncodeToString(ed25519.Sign(privateKey, []byte(input))))
	return req
}

func TestTunnelDeletionPreservesAllocationsAndUsage(t *testing.T) {
	f := newTunnelApp(t)
	a := f.allocate(t)
	start := time.Now().UTC()
	event := node.UsageEvent{NodeID: f.heartbeat.NodeID, Type: "usage", TunnelID: a.TunnelID, AccountID: f.account, StartedAt: &start, BytesClientToServer: 123}
	if err := f.coordinator.ApplyUsage(event); err != nil {
		t.Fatal(err)
	}
	id := uuid.MustParse(f.deviceID)
	if err := f.db.Delete(&model.Device{}, "id = ?", id).Error; err != nil {
		t.Fatal(err)
	}
	_, err := f.coordinator.Ticket(f.account, a.TunnelID, f.deviceID)
	assertCode(t, err, 2010)
	var allocation model.TunnelAllocation
	if err = f.db.First(&allocation, "tunnel_id = ?", a.TunnelID).Error; err != nil {
		t.Fatal("allocation cascaded", err)
	}
	var usage model.TunnelUsageRecord
	if err = f.db.First(&usage, "tunnel_id = ?", a.TunnelID).Error; err != nil || usage.BytesClientToServer != 123 {
		t.Fatal("usage lost", err)
	}
	event.Type = "ended"
	end := time.Now().UTC()
	event.EndedAt = &end
	event.BytesClientToServer = 456
	if err = f.coordinator.ApplyUsage(event); err != nil {
		t.Fatal("running tunnel could not finish", err)
	}
}
func TestTunnelUsageOrderingAndRelease(t *testing.T) {
	f := newTunnelApp(t)
	a := f.allocate(t)
	future := f.exchangeUntil(t, a.TunnelID).Add(92 * time.Second)
	f.coordinator.SetClock(func() time.Time { return future })
	n, err := f.coordinator.ReleaseExpired()
	if err != nil || n != 1 {
		t.Fatalf("release: %d %v", n, err)
	}
	start := time.Now().UTC()
	event := node.UsageEvent{NodeID: f.heartbeat.NodeID, Type: "started", TunnelID: a.TunnelID, AccountID: f.account, StartedAt: &start}
	if err = f.coordinator.ApplyUsage(event); err != nil {
		t.Fatal(err)
	}
	var allocation model.TunnelAllocation
	f.db.First(&allocation, "tunnel_id = ?", a.TunnelID)
	if allocation.ReleasedAt != nil || allocation.StartedAt == nil {
		t.Fatal("late start did not restore")
	}
	event.Type = "usage"
	event.BytesClientToServer = 100
	event.BytesServerToClient = 40
	for i := 0; i < 2; i++ {
		if err = f.coordinator.ApplyUsage(event); err != nil {
			t.Fatal(err)
		}
	}
	var total model.TunnelDailyUsage
	f.db.First(&total, "account_id = ?", f.account)
	if total.Bytes != 140 {
		t.Fatalf("duplicate bytes: %d", total.Bytes)
	}
	f.heartbeat.NodeID = uuid.NewString()
	f.beat(t)
	event.BytesClientToServer = 120
	if err = f.coordinator.ApplyUsage(event); err != nil {
		t.Fatal(err)
	}
	allocation = model.TunnelAllocation{}
	f.db.First(&allocation, "tunnel_id = ?", a.TunnelID)
	if allocation.ReleasedAt == nil {
		t.Fatal("old node restored allocation")
	}
	event.Type = "ended"
	event.EndedAt = &future
	if err = f.coordinator.ApplyUsage(event); err != nil {
		t.Fatal(err)
	}
	event.Type = "started"
	event.BytesClientToServer = 999
	if err = f.coordinator.ApplyUsage(event); err != nil {
		t.Fatal(err)
	}
	allocation = model.TunnelAllocation{}
	f.db.First(&allocation, "tunnel_id = ?", a.TunnelID)
	if allocation.EndedAt == nil || allocation.BytesClientToServer != 120 {
		t.Fatal("end was not terminal")
	}
}
func TestTunnelConcurrentAllocationAndValidationOrder(t *testing.T) {
	f := newTunnelApp(t)
	var wait sync.WaitGroup
	ids := make(chan string, 8)
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			a, err := f.coordinator.Allocate(f.account, f.deviceID, f.request)
			if err != nil {
				errs <- err
				return
			}
			ids <- a.TunnelID
		}()
	}
	wait.Wait()
	close(ids)
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	id := ""
	for got := range ids {
		if id != "" && id != got {
			t.Fatal("multiple allocations")
		}
		id = got
	}
	var count int64
	f.db.Model(&model.TunnelAllocation{}).Count(&count)
	if count != 1 {
		t.Fatal(count)
	}
	request := f.request
	request.PeerDeviceID = f.deviceID
	_, err := f.coordinator.Allocate(f.account, f.deviceID, request)
	assertCode(t, err, 7003)
	request = f.request
	request.RequestID = uuid.NewString()
	request.PeerDeviceID = uuid.NewString()
	_, err = f.coordinator.Allocate(f.account, f.deviceID, request)
	assertCode(t, err, 2010)
	_, err = f.coordinator.Ticket(f.account, uuid.NewString(), f.deviceID)
	assertCode(t, err, 7004)
	_, err = f.coordinator.Ticket(f.account, id, uuid.NewString())
	assertCode(t, err, 2010)
	third := model.Device{ID: uuid.New(), UserID: uuid.MustParse(f.account), Name: "third", Type: "linux", PublicKey: "test"}
	f.db.Create(&third)
	_, err = f.coordinator.Ticket(f.account, id, third.ID.String())
	assertCode(t, err, 7004)
}
func TestTunnelAvailabilityHealthKeysAndQuotas(t *testing.T) {
	f := newTunnelApp(t)
	a := f.allocate(t)
	// Being full prevents new allocation but does not prevent joining existing work.
	f.heartbeat.Load.ActiveTunnels = 1000
	f.beat(t)
	_, err := f.coordinator.Ticket(f.account, a.TunnelID, f.request.PeerDeviceID)
	if err != nil {
		t.Fatal("capacity blocked existing ticket", err)
	}
	available, err := f.coordinator.Availability(f.account)
	if err != nil || available.Available {
		t.Fatal("full node available")
	}
	f.heartbeat.Load.ActiveTunnels = 0
	f.heartbeat.KeysRevision = uuid.NewString()
	if _, err = f.registry.Heartbeat(context.Background(), f.heartbeat); err != nil {
		t.Fatal(err)
	}
	_, err = f.coordinator.Ticket(f.account, a.TunnelID, f.deviceID)
	assertCode(t, err, 7006)
	f.beat(t)
	f.registry.SetClock(func() time.Time { return time.Now().Add(31 * time.Second) })
	available, _ = f.coordinator.Availability(f.account)
	if available.Available {
		t.Fatal("unhealthy node available")
	}
	f.registry.SetClock(time.Now)
	f.heartbeat.State = "draining"
	f.beat(t)
	available, _ = f.coordinator.Availability(f.account)
	if available.Available {
		t.Fatal("draining node available")
	}
	f.heartbeat.State = "active"
	f.beat(t)
	cfg := f.cfg.Tunnel
	cfg.ConcurrentLimit = 1
	quota, _ := coordinator.New(f.db, f.registry, cfg)
	available, _ = quota.Availability(f.account)
	if !available.Available {
		t.Fatal("quota affected availability")
	}
	request := f.request
	request.RequestID = uuid.NewString()
	_, err = quota.Allocate(f.account, f.deviceID, request)
	assertCode(t, err, 7007)
	cfg.Enabled = false
	disabled, _ := coordinator.New(f.db, f.registry, cfg)
	available, _ = disabled.Availability(f.account)
	if available.Available {
		t.Fatal("disabled")
	}
	_, err = disabled.Allocate(f.account, f.deviceID, request)
	assertCode(t, err, 7001)
}
func TestTunnelInternalAPIIsolation(t *testing.T) {
	f := newTunnelApp(t)
	internal := httptest.NewServer(handler.NewInternalRouter(zap.NewNop(), f.registry, "secret", f.coordinator))
	defer internal.Close()
	response, err := http.Post(internal.URL+"/internal/nodes/v1/heartbeat", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 400 {
		t.Fatal(response.StatusCode)
	}
	for _, path := range []string{"/api/not-implemented", "/internal/nodes/v1/heartbeat"} {
		response = f.requestHTTP("POST", path, map[string]string{})
		if response.StatusCode != 404 {
			t.Fatal(response.StatusCode)
		}
		response.Body.Close()
	}
	response = f.requestHTTP("DELETE", "/api/v1/tunnels", nil)
	if response.StatusCode != 404 && response.StatusCode != 405 {
		t.Fatal(response.StatusCode)
	}
	response.Body.Close()
}
