package integration_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"colink-server/internal/tunnel/interop"
)

// This explicitly opt-in test builds the actual command and plays both client
// roles over its published fixture. It requires neither Postgres nor TLS files.
func TestInteropGoClients(t *testing.T) {
	if os.Getenv("COLINK_TUNNEL_INTEROP_GO_TEST") != "1" {
		t.Skip("set COLINK_TUNNEL_INTEROP_GO_TEST=1 to exercise the interop command")
	}
	binary := filepath.Join(t.TempDir(), "tunnel-interop")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	if output, err := exec.Command("go", "build", "-o", binary, "../../cmd/tunnel-interop").CombinedOutput(); err != nil {
		t.Fatalf("build interop command: %v\n%s", err, output)
	}

	var previousTunnelID string
	for _, requesterTLSRole := range []string{"client", "server"} {
		t.Run("requester-"+requesterTLSRole, func(t *testing.T) {
			running := startInteropTool(t, binary, requesterTLSRole, true)
			fixture := validateInteropFixture(t, running.fixtureData, requesterTLSRole, previousTunnelID)
			previousTunnelID = fixture.TunnelID
			clientID, serverID := interop.RequesterDeviceID, interop.PeerDeviceID
			if requesterTLSRole == "server" {
				clientID, serverID = serverID, clientID
			}
			certificate, fingerprint, err := newSelfSignedCertificate()
			if err != nil {
				t.Fatal(err)
			}
			client, server, _ := runHTTPExchange(t, fixture.NodeURL, fixture.Devices[clientID].Ticket, fixture.Devices[serverID].Ticket, fixture.SessionSecret, certificate, fingerprint)
			if client.sent != interopBodyBytes || client.received != interopBodyBytes || server.sent != interopBodyBytes || server.received != interopBodyBytes {
				t.Fatalf("unexpected interop counts: client=%+v server=%+v", client, server)
			}
			waitInteropExit(t, running)
			assertNodeDiagnostics(t, running.output.String(), 1000, 1000, true)
			t.Log(running.output.String())
		})
	}

	t.Run("fingerprint-mismatch", func(t *testing.T) {
		running := startInteropTool(t, binary, "client", false)
		fixture := validateInteropFixture(t, running.fixtureData, "client", "")
		certificate, fingerprint, err := newSelfSignedCertificate()
		if err != nil {
			t.Fatal(err)
		}
		_ = runFingerprintMismatch(t, fixture.NodeURL, fixture.Devices[interop.RequesterDeviceID].Ticket, fixture.Devices[interop.PeerDeviceID].Ticket, certificate, fingerprint)
		waitInteropExit(t, running)
		assertNodeDiagnostics(t, running.output.String(), 1000, 1000, false)
	})

	t.Run("stdin-eof", func(t *testing.T) {
		running := startInteropTool(t, binary, "client", false)
		if err := running.stdin.Close(); err != nil {
			t.Fatal(err)
		}
		waitInteropExit(t, running)
	})

	t.Run("invalid-role", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "fixture.json")
		output, err := exec.Command(binary, "-fixture", path, "-requester-tls-role", "invalid").CombinedOutput()
		if err == nil || !strings.Contains(string(output), "-requester-tls-role must be client or server") {
			t.Fatalf("invalid role accepted: %v %s", err, output)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("published fixture for invalid role")
		}
	})
}

type runningInteropTool struct {
	stdin       io.WriteCloser
	done        <-chan error
	output      *interopOutput
	fixtureData []byte
}

func startInteropTool(t *testing.T, binary, requesterTLSRole string, replaceExisting bool) *runningInteropTool {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fixture.json")
	if replaceExisting {
		if err := os.WriteFile(path, []byte("stale fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	output := &interopOutput{ready: make(chan struct{})}
	command := exec.Command(binary, "-fixture", path, "-requester-tls-role", requesterTLSRole)
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	command.Stdout, command.Stderr = output, output
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	t.Cleanup(func() {
		_ = stdin.Close()
		if command.Process != nil {
			_ = command.Process.Kill()
		}
	})
	select {
	case <-output.ready:
	case err := <-done:
		t.Fatalf("tool exited before fixture: %v\n%s", err, output.String())
	case <-time.After(5 * time.Second):
		t.Fatal("tool did not publish fixture")
	}
	fixtureData, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return &runningInteropTool{stdin: stdin, done: done, output: output, fixtureData: fixtureData}
}

func validateInteropFixture(t *testing.T, data []byte, requesterTLSRole, previousTunnelID string) interop.Fixture {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	assertJSONKeys(t, raw, []string{"nodeUrl", "tunnelId", "requesterDeviceId", "peerDeviceId", "sessionSecret", "devices"})
	var fixture interop.Fixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	tunnelID, err := uuid.Parse(fixture.TunnelID)
	if err != nil || tunnelID.Version() != 4 || fixture.TunnelID == previousTunnelID {
		t.Fatal("invalid or reused tunnel UUID")
	}
	secret, err := base64.RawURLEncoding.DecodeString(fixture.SessionSecret)
	if err != nil || len(secret) != 32 || strings.Contains(fixture.SessionSecret, "=") {
		t.Fatal("sessionSecret is not 32-byte unpadded base64url")
	}
	if fixture.RequesterDeviceID != interop.RequesterDeviceID || fixture.PeerDeviceID != interop.PeerDeviceID || len(fixture.Devices) != 2 || !strings.HasPrefix(fixture.NodeURL, "ws://127.0.0.1:") {
		t.Fatal("incorrect fixture context")
	}
	wantTLSRoles := map[string]string{
		interop.RequesterDeviceID: requesterTLSRole,
		interop.PeerDeviceID:      "server",
	}
	if requesterTLSRole == "server" {
		wantTLSRoles[interop.PeerDeviceID] = "client"
	}
	var rawDevices map[string]map[string]json.RawMessage
	if err := json.Unmarshal(raw["devices"], &rawDevices); err != nil {
		t.Fatal(err)
	}
	for _, deviceID := range []string{interop.RequesterDeviceID, interop.PeerDeviceID} {
		device, ok := fixture.Devices[deviceID]
		if !ok || device.TLSRole != wantTLSRoles[deviceID] || device.Ticket == "" {
			t.Fatalf("invalid device fixture for %s", deviceID)
		}
		assertJSONKeys(t, rawDevices[deviceID], []string{"side", "tlsRole", "ticket"})
		wantSide := "peer"
		if deviceID == interop.RequesterDeviceID {
			wantSide = "requester"
		}
		if device.Side != wantSide {
			t.Fatalf("wrong side for %s", deviceID)
		}
	}
	return fixture
}

func assertJSONKeys(t *testing.T, values map[string]json.RawMessage, want []string) {
	t.Helper()
	if len(values) != len(want) {
		t.Fatalf("unexpected JSON fields: got=%v want=%v", mapKeys(values), want)
	}
	for _, key := range want {
		if _, ok := values[key]; !ok {
			t.Fatalf("missing JSON field %q in %v", key, mapKeys(values))
		}
	}
}

func mapKeys(values map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	return keys
}

func waitInteropExit(t *testing.T, running *runningInteropTool) {
	t.Helper()
	select {
	case err := <-running.done:
		if err != nil {
			t.Fatalf("tool failed: %v\n%s", err, running.output.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("tool did not exit after tunnel ended\n%s", running.output.String())
	}
}

var diagnosticsPattern = regexp.MustCompile(`requesterCloseCode=(\d+) peerCloseCode=(\d+) bytesRequesterToPeer=(\d+) bytesPeerToRequester=(\d+)`)

func assertNodeDiagnostics(t *testing.T, output string, clientCode, serverCode int, multiMiB bool) {
	t.Helper()
	match := diagnosticsPattern.FindStringSubmatch(output)
	if match == nil {
		t.Fatalf("missing node diagnostics: %s", output)
	}
	values := make([]int64, 4)
	for index := range values {
		value, err := strconv.ParseInt(match[index+1], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		values[index] = value
	}
	if values[0] != int64(clientCode) || values[1] != int64(serverCode) {
		t.Fatalf("unexpected close codes: %d %d", values[0], values[1])
	}
	if multiMiB && (values[2] <= interopBodyBytes || values[3] <= interopBodyBytes) {
		t.Fatalf("unexpected byte counts: %d %d", values[2], values[3])
	}
}

type interopOutput struct {
	mu     sync.Mutex
	buffer bytes.Buffer
	ready  chan struct{}
	once   sync.Once
}

func (o *interopOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	n, err := o.buffer.Write(p)
	if strings.Contains(o.buffer.String(), "INTEROP NODE ready") {
		o.once.Do(func() { close(o.ready) })
	}
	return n, err
}

func (o *interopOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buffer.String()
}
