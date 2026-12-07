// Package interop provides the opt-in, loopback-only cross-client test node.
// Production binaries do not import this package.
package interop

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/google/uuid"

	"colink-server/internal/node"
	"colink-server/internal/tunnel/relay"
	"colink-server/internal/tunnel/token"
)

const (
	RequesterDeviceID = "660e8400-e29b-41d4-a716-446655440001"
	PeerDeviceID      = "770e8400-e29b-41d4-a716-446655440002"
)

type Fixture struct {
	NodeURL           string            `json:"nodeUrl"`
	TunnelID          string            `json:"tunnelId"`
	RequesterDeviceID string            `json:"requesterDeviceId"`
	PeerDeviceID      string            `json:"peerDeviceId"`
	SessionSecret     string            `json:"sessionSecret"`
	Devices           map[string]Device `json:"devices"`
}

type Device struct {
	Side    string `json:"side"`
	TLSRole string `json:"tlsRole"`
	Ticket  string `json:"ticket"`
}

// Run publishes one single-use fixture, then serves until cancellation or the
// tunnel closes. Its signing key and node identity are ephemeral; no database is involved.
func Run(ctx context.Context, fixturePath, requesterTLSRole string, stdout io.Writer) error {
	if fixturePath == "" {
		return errors.New("-fixture is required")
	}
	if requesterTLSRole != "client" && requesterTLSRole != "server" {
		return errors.New("-requester-tls-role must be client or server")
	}
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	nodeID := uuid.NewString()
	issuer, err := token.NewIssuer("interop", privateKey, 10*time.Minute)
	if err != nil {
		return err
	}
	verifier, err := token.NewVerifier(map[string]ed25519.PublicKey{"interop": publicKey}, nodeID)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()

	sessionSecretBytes := make([]byte, 32)
	if _, err := rand.Read(sessionSecretBytes); err != nil {
		return err
	}
	fixture := Fixture{
		NodeURL:           "ws://" + listener.Addr().String() + "/tunnel/v1",
		TunnelID:          uuid.NewString(),
		RequesterDeviceID: RequesterDeviceID,
		PeerDeviceID:      PeerDeviceID,
		SessionSecret:     base64.RawURLEncoding.EncodeToString(sessionSecretBytes),
		Devices:           make(map[string]Device),
	}
	request := token.IssueRequest{
		AccountID:     uuid.NewString(),
		TunnelID:      fixture.TunnelID,
		NodeID:        nodeID,
		ExchangeUntil: time.Now().UTC().Add(10 * time.Minute),
		Limits: token.Limits{
			MaxDurationSec: 600,
			IdleSec:        120,
			PairingSec:     120,
			StallSec:       30,
		},
	}
	tlsRoles := map[string]string{
		RequesterDeviceID: requesterTLSRole,
		PeerDeviceID:      oppositeTLSRole(requesterTLSRole),
	}
	sides := map[string]string{RequesterDeviceID: "requester", PeerDeviceID: "peer"}
	for _, deviceID := range []string{RequesterDeviceID, PeerDeviceID} {
		request.DeviceID = deviceID
		request.Side = sides[deviceID]
		ticket, err := issuer.Issue(request)
		if err != nil {
			return err
		}
		fixture.Devices[deviceID] = Device{Side: request.Side, TLSRole: tlsRoles[deviceID], Ticket: ticket.Value}
	}

	reports := &diagnostics{stdout: stdout, done: make(chan struct{})}
	relayServer := relay.NewServer(verifier, reports)
	relayServer.SetCloseObserver(reports.closed)
	server := &http.Server{Handler: relayServer.Handler(), ReadHeaderTimeout: 5 * time.Second}
	defer server.Close()
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()
	if err := writeFixture(fixturePath, fixture); err != nil {
		return err
	}
	reports.mu.Lock()
	_, err = fmt.Fprintf(stdout, "INTEROP NODE ready fixture=%s nodeUrl=%s tunnelId=%s requesterTLSRole=%s\n", fixturePath, fixture.NodeURL, fixture.TunnelID, requesterTLSRole)
	reports.mu.Unlock()
	if err != nil {
		return err
	}
	select {
	case <-reports.done:
		return nil
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		relayServer.BeginDrain(0)
		if relayServer.OpenTunnels() > 0 {
			timer := time.NewTimer(2 * time.Second)
			defer timer.Stop()
			select {
			case <-reports.done:
			case <-timer.C:
			}
		}
		return nil
	}
}

func oppositeTLSRole(role string) string {
	if role == "client" {
		return "server"
	}
	return "client"
}

func writeFixture(path string, fixture Fixture) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".tunnel-interop-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(fixture); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return replaceFile(file.Name(), path)
}

type diagnostics struct {
	mu     sync.Mutex
	stdout io.Writer
	ended  node.UsageEvent
	done   chan struct{}
}

func (d *diagnostics) Report(event node.UsageEvent) {
	if event.Type == "ended" {
		d.mu.Lock()
		d.ended = event
		d.mu.Unlock()
	}
}

func (d *diagnostics) closed(tunnelID string, requesterCode, peerCode int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	fmt.Fprintf(d.stdout, "INTEROP NODE ended tunnelId=%s requesterCloseCode=%d peerCloseCode=%d bytesRequesterToPeer=%d bytesPeerToRequester=%d\n",
		tunnelID, requesterCode, peerCode, d.ended.BytesClientToServer, d.ended.BytesServerToClient)
	time.AfterFunc(1100*time.Millisecond, func() { close(d.done) })
}
