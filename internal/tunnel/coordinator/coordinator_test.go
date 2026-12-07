package coordinator

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/maxmind/mmdbwriter"
	"github.com/maxmind/mmdbwriter/mmdbtype"

	"colink-server/internal/model"
	"colink-server/internal/node"
	"colink-server/internal/pkg"
)

func TestRetryExchangeDeadlinePrecedesReleasedNode(t *testing.T) {
	now := time.Now().UTC()
	releasedAt := now.Add(-time.Second)
	allocation := &model.TunnelAllocation{
		RequestHash:   []byte("request"),
		ExchangeUntil: now,
		ReleasedAt:    &releasedAt,
	}
	coordinator := &Coordinator{now: func() time.Time { return now }}
	_, err := coordinator.retry(allocation, allocation.RequestHash, uuid.New())
	var appErr *pkg.AppError
	if !errors.As(err, &appErr) || appErr.Code != pkg.CodeTicketExchangeClosed {
		t.Fatalf("want exchange-closed precedence, got %v", err)
	}
}

func TestDeadlineResponseUsesOnlyRelativeFields(t *testing.T) {
	payload, err := json.Marshal(AllocationResult{
		TunnelID: "tunnel", NodeURL: "wss://node.test/tunnel/v1", Ticket: "ticket",
		TicketExpiresInMS: 123, ExchangeExpiresInMS: 456,
	})
	if err != nil {
		t.Fatal(err)
	}
	value := string(payload)
	for _, field := range []string{"ticketExpiresInMs", "exchangeExpiresInMs"} {
		if !strings.Contains(value, `"`+field+`"`) {
			t.Fatalf("missing %s: %s", field, value)
		}
	}
	for _, field := range []string{"ticketExpiresAt", "exchangeUntil"} {
		if strings.Contains(value, `"`+field+`"`) {
			t.Fatalf("legacy field %s present: %s", field, value)
		}
	}
}

func TestRemainingMillisecondsFloorsAndClamps(t *testing.T) {
	now := time.Unix(100, 0)
	cases := []struct {
		deadline time.Time
		want     int64
	}{
		{deadline: now.Add(1500*time.Microsecond + 999*time.Nanosecond), want: 1},
		{deadline: now, want: 0},
		{deadline: now.Add(-time.Nanosecond), want: 0},
	}
	for _, test := range cases {
		if got := remainingMilliseconds(test.deadline, now); got != test.want {
			t.Fatalf("remainingMilliseconds() = %d, want %d", got, test.want)
		}
	}
}

func TestAllocationHashCanonicalUUIDs(t *testing.T) {
	deviceID := uuid.NewString()
	r := AllocateRequest{PeerDeviceID: uuid.NewString()}
	a := string(requestHash(deviceID, r))
	deviceID = strings.ToUpper(deviceID)
	if a != string(requestHash(deviceID, r)) {
		t.Fatal("equivalent UUIDs conflict")
	}
	r.PeerDeviceID = uuid.NewString()
	if a == string(requestHash(deviceID, r)) {
		t.Fatal("peer device omitted from request hash")
	}
}

func TestValidateAllocateRequest(t *testing.T) {
	deviceID := uuid.NewString()
	request := AllocateRequest{
		PeerDeviceID: uuid.NewString(),
		RequestID:    uuid.NewString(),
	}
	if _, err := validateAllocateRequest(uuid.NewString(), deviceID, request); err != nil {
		t.Fatalf("valid request rejected: %v", err)
	}

	request.RequestID = "invalid"
	_, err := validateAllocateRequest(uuid.NewString(), deviceID, request)
	var appErr *pkg.AppError
	if !errors.As(err, &appErr) || appErr.Code != pkg.CodeInvalidRequestBody {
		t.Fatalf("want invalid request body, got %v", err)
	}
}

func TestRateLimiterRollingWindowAndCleanup(t *testing.T) {
	r := newRateLimiter()
	now := time.Now()
	if !r.Allow("first", 1, time.Minute, now) || r.Allow("first", 1, time.Minute, now.Add(time.Second)) {
		t.Fatal("limit ignored")
	}
	if !r.Allow("other", 1, time.Minute, now.Add(time.Minute)) {
		t.Fatal("new device blocked")
	}
	if _, ok := r.history["first"]; ok {
		t.Fatal("expired device history retained")
	}
}

func TestGeoIPMMDBLookup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "geo.mmdb")
	tree, err := mmdbwriter.New(mmdbwriter.Options{DatabaseType: "GeoLite2-City", IPVersion: 6, IncludeReservedNetworks: true})
	if err != nil {
		t.Fatal(err)
	}
	_, network, _ := net.ParseCIDR("198.51.100.0/24")
	record := mmdbtype.Map{
		mmdbtype.String("location"): mmdbtype.Map{
			mmdbtype.String("latitude"):  mmdbtype.Float64(35.68),
			mmdbtype.String("longitude"): mmdbtype.Float64(139.77),
		},
	}
	if err := tree.Insert(network, record); err != nil {
		t.Fatal(err)
	}
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tree.WriteTo(file); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err = file.Close(); err != nil {
		t.Fatal(err)
	}
	geo, err := loadGeoLocator(path)
	if err != nil {
		t.Fatal(err)
	}
	location := geo.lookup("198.51.100.42")
	if location == nil || location.Latitude != 35.68 || location.Longitude != 139.77 || geo.lookup("203.0.113.1") != nil {
		t.Fatalf("unexpected lookup result: %+v", location)
	}
}

func TestSelectNodeUsesWorstKnownLegThenLoad(t *testing.T) {
	tokyo := model.Node{ID: uuid.New(), ActiveTunnels: 1}
	hongKong := model.Node{ID: uuid.New(), ActiveTunnels: 3}
	sanFrancisco := model.Node{ID: uuid.New(), ActiveTunnels: 0}
	locations := map[uuid.UUID]*node.Location{
		tokyo.ID:        {Latitude: 35.68, Longitude: 139.77},
		hongKong.ID:     {Latitude: 22.32, Longitude: 114.17},
		sanFrancisco.ID: {Latitude: 37.77, Longitude: -122.42},
	}
	selected := selectNode([]model.Node{tokyo, hongKong, sanFrancisco}, []*node.Location{
		{Latitude: 35.68, Longitude: 139.77},
		{Latitude: 1.35, Longitude: 103.82},
	}, func(candidate model.Node) *node.Location { return locations[candidate.ID] })
	if selected == nil || selected.ID != hongKong.ID {
		t.Fatalf("selected %+v; expected Hong Kong compromise", selected)
	}
	selected = selectNode([]model.Node{tokyo, sanFrancisco}, nil, func(model.Node) *node.Location { return nil })
	if selected == nil || selected.ID != sanFrancisco.ID {
		t.Fatalf("load-only fallback selected %+v", selected)
	}
}
