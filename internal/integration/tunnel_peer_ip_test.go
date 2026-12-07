package integration_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/maxmind/mmdbwriter"
	"github.com/maxmind/mmdbwriter/mmdbtype"
	"go.uber.org/zap"

	"colink-server/internal/handler"
	"colink-server/internal/node"
	"colink-server/internal/tunnel/coordinator"
)

func TestTunnelPeerLocationUsesProxiedWebSocketClientIP(t *testing.T) {
	f := newTunnelApp(t)
	f.server.Close()
	geoPath := filepath.Join(t.TempDir(), "geo.mmdb")
	writeIntegrationMMDB(t, geoPath, map[string]node.Location{
		"127.0.0.0/8":     {Latitude: 35.68, Longitude: 139.77},
		"198.51.100.0/24": {Latitude: 22.32, Longitude: 114.17},
	})
	f.cfg.Tunnel.GeoIPDB = geoPath
	var err error
	f.coordinator, err = coordinator.New(f.db, f.registry, f.cfg.Tunnel)
	if err != nil {
		t.Fatal(err)
	}
	f.server = httptest.NewServer(handler.NewMainRouter(f.cfg, f.db, zap.NewNop(), f.coordinator))

	// Tokyo and Hong Kong nodes have the same worst-leg distance for a Tokyo
	// requester and Hong Kong peer, so the less-loaded Hong Kong node wins.
	// Using the peer socket's loopback address would instead select Tokyo.
	f.heartbeat.Location = &node.Location{Latitude: 35.68, Longitude: 139.77}
	f.heartbeat.Load.ActiveTunnels = 1
	f.beat(t)
	otherNode := f.heartbeat
	otherNode.NodeID = uuid.NewString()
	otherNode.BaseURL = "ws://hong-kong.example"
	otherNode.Location = &node.Location{Latitude: 22.32, Longitude: 114.17}
	otherNode.Load = node.Load{}
	if _, err := f.registry.Heartbeat(context.Background(), otherNode); err != nil {
		t.Fatal(err)
	}

	ticket := decodeOK[ticketResult](t, f.requestHTTP(http.MethodPost, "/api/v1/ws/ticket", map[string]string{"deviceId": f.request.PeerDeviceID}))
	address := "ws" + strings.TrimPrefix(f.server.URL, "http") + "/ws/v1?ticket=" + url.QueryEscape(ticket.Ticket) + "&businessVersion=1.0.0"
	peer, response, err := websocket.DefaultDialer.Dial(address, http.Header{"X-Forwarded-For": []string{"198.51.100.42"}})
	if err != nil {
		if response != nil {
			response.Body.Close()
		}
		t.Fatal(err)
	}
	defer peer.Close()

	// A Pong proves the server registered the connection and started its
	// reader, avoiding a race between the upgrade and the allocation request.
	pong := make(chan struct{}, 1)
	peer.SetPongHandler(func(string) error { pong <- struct{}{}; return nil })
	go func() { _, _, _ = peer.ReadMessage() }()
	if err := peer.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-pong:
	case <-time.After(2 * time.Second):
		t.Fatal("peer connection was not registered")
	}

	allocation := decodeOK[coordinator.AllocationResult](t, f.requestHTTP(http.MethodPost, "/api/v1/tunnels", f.request))
	want, _ := node.ProtocolURL(otherNode.BaseURL, node.ProtocolV1)
	if allocation.NodeURL != want {
		t.Fatalf("selected %s; expected proxied peer location to select %s", allocation.NodeURL, want)
	}
}

func writeIntegrationMMDB(t *testing.T, path string, locations map[string]node.Location) {
	t.Helper()
	tree, err := mmdbwriter.New(mmdbwriter.Options{DatabaseType: "GeoLite2-City", IPVersion: 6, IncludeReservedNetworks: true})
	if err != nil {
		t.Fatal(err)
	}
	for raw, location := range locations {
		_, network, err := net.ParseCIDR(raw)
		if err != nil {
			t.Fatal(err)
		}
		record := mmdbtype.Map{
			mmdbtype.String("location"): mmdbtype.Map{
				mmdbtype.String("latitude"):  mmdbtype.Float64(location.Latitude),
				mmdbtype.String("longitude"): mmdbtype.Float64(location.Longitude),
			},
		}
		if err := tree.Insert(network, record); err != nil {
			t.Fatal(err)
		}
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
}
