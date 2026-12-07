package integration_test

import (
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"

	"colink-server/internal/tunnel/relay"
	"colink-server/internal/tunnel/token"
)

const (
	interopBodyBytes      = 4 << 20
	requestPlaintextMark  = "COLINK-REQUEST-PLAINTEXT-MARKER"
	responsePlaintextMark = "COLINK-RESPONSE-PLAINTEXT-MARKER"
)

type wsStream struct {
	ws      *websocket.Conn
	reader  io.Reader
	writeMu sync.Mutex
	written bytes.Buffer
}

func (s *wsStream) Read(p []byte) (int, error) {
	for {
		if s.reader == nil {
			kind, reader, err := s.ws.NextReader()
			if err != nil {
				return 0, err
			}
			if kind != websocket.BinaryMessage {
				return 0, errors.New("non-binary TLS stream")
			}
			s.reader = reader
		}
		n, err := s.reader.Read(p)
		if err == io.EOF {
			s.reader = nil
			if n > 0 {
				return n, nil
			}
			continue
		}
		return n, err
	}
}

func (s *wsStream) Write(p []byte) (int, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, _ = s.written.Write(p)
	total := 0
	for len(p) > 0 {
		n := len(p)
		if n > 64*1024 {
			n = 64 * 1024
		}
		if err := s.ws.WriteMessage(websocket.BinaryMessage, p[:n]); err != nil {
			return total, err
		}
		total += n
		p = p[n:]
	}
	return total, nil
}

func (s *wsStream) writtenBytes() []byte {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return append([]byte(nil), s.written.Bytes()...)
}

func (s *wsStream) Close() error                       { return s.ws.Close() }
func (s *wsStream) LocalAddr() net.Addr                { return s.ws.LocalAddr() }
func (s *wsStream) RemoteAddr() net.Addr               { return s.ws.RemoteAddr() }
func (s *wsStream) SetReadDeadline(t time.Time) error  { return s.ws.SetReadDeadline(t) }
func (s *wsStream) SetWriteDeadline(t time.Time) error { return s.ws.SetWriteDeadline(t) }
func (s *wsStream) SetDeadline(t time.Time) error {
	if err := s.SetReadDeadline(t); err != nil {
		return err
	}
	return s.SetWriteDeadline(t)
}

func dialTunnel(t *testing.T, nodeURL, ticket string) *wsStream {
	t.Helper()
	connection, response, err := websocket.DefaultDialer.Dial(nodeURL, http.Header{"Authorization": []string{"Bearer " + ticket}})
	if err != nil {
		if response != nil {
			response.Body.Close()
		}
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connection.Close() })
	return &wsStream{ws: connection}
}

func waitPaired(t *testing.T, stream *wsStream) {
	t.Helper()
	_ = stream.ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	kind, payload, err := stream.ws.ReadMessage()
	if err != nil || kind != websocket.TextMessage || string(payload) != `{"type":"paired"}` {
		t.Fatalf("pairing: kind=%d payload=%s err=%v", kind, payload, err)
	}
	_ = stream.ws.SetReadDeadline(time.Time{})
}

func readWebSocketClose(stream *wsStream, want int) error {
	_ = stream.ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		_, _, err := stream.ws.ReadMessage()
		if err == nil {
			continue
		}
		var closeErr *websocket.CloseError
		if !errors.As(err, &closeErr) || closeErr.Code != want || closeErr.Text != "" {
			return fmt.Errorf("want WebSocket close %d without reason: %w", want, err)
		}
		return nil
	}
}

func newSelfSignedCertificate() (tls.Certificate, [32]byte, error) {
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, [32]byte{}, err
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "CoLink tunnel interop"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &privateKey.PublicKey, privateKey)
	if err != nil {
		return tls.Certificate{}, [32]byte{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: privateKey}, sha256.Sum256(der), nil
}

type fingerprintMismatchError struct {
	want [32]byte
	got  [32]byte
}

func (e *fingerprintMismatchError) Error() string {
	return fmt.Sprintf("certificate fingerprint mismatch: want %x got %x", e.want, e.got)
}

func pinnedTLSClientConfig(fingerprint [32]byte) *tls.Config {
	return &tls.Config{
		MinVersion:         tls.VersionTLS13,
		MaxVersion:         tls.VersionTLS13,
		NextProtos:         []string{"http/1.1"},
		InsecureSkipVerify: true, // The self-signed certificate is authenticated by the pinned SHA-256 fingerprint below.
		VerifyConnection: func(state tls.ConnectionState) error {
			if state.Version != tls.VersionTLS13 || state.NegotiatedProtocol != "http/1.1" || len(state.PeerCertificates) != 1 {
				return errors.New("unexpected TLS parameters")
			}
			actual := sha256.Sum256(state.PeerCertificates[0].Raw)
			if subtle.ConstantTimeCompare(actual[:], fingerprint[:]) != 1 {
				return &fingerprintMismatchError{want: fingerprint, got: actual}
			}
			return nil
		},
	}
}

func tlsServerConfig(certificate tls.Certificate) *tls.Config {
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		MaxVersion:   tls.VersionTLS13,
		NextProtos:   []string{"http/1.1"},
		Certificates: []tls.Certificate{certificate},
	}
}

func patternedBody(modulo int) []byte {
	body := make([]byte, interopBodyBytes)
	for index := range body {
		body[index] = byte(index % modulo)
	}
	return body
}

type httpExchangeResult struct {
	sent     int64
	received int64
}

type tlsWire struct {
	clientToServer []byte
	serverToClient []byte
}

func runHTTPExchange(t *testing.T, nodeURL, clientTicket, serverTicket, sessionSecret string, certificate tls.Certificate, fingerprint [32]byte) (httpExchangeResult, httpExchangeResult, tlsWire) {
	t.Helper()
	clientStream := dialTunnel(t, nodeURL, clientTicket)
	serverStream := dialTunnel(t, nodeURL, serverTicket)
	waitPaired(t, clientStream)
	waitPaired(t, serverStream)

	requestBody := patternedBody(251)
	responseBody := patternedBody(241)
	requestHash := sha256.Sum256(requestBody)
	serverResult := make(chan struct {
		result httpExchangeResult
		err    error
	}, 1)
	go func() {
		result := httpExchangeResult{}
		serverTLS := tls.Server(serverStream, tlsServerConfig(certificate))
		_ = serverTLS.SetDeadline(time.Now().Add(30 * time.Second))
		if err := serverTLS.Handshake(); err != nil {
			serverResult <- struct {
				result httpExchangeResult
				err    error
			}{result, err}
			return
		}
		request, err := http.ReadRequest(bufio.NewReader(serverTLS))
		if err != nil {
			serverResult <- struct {
				result httpExchangeResult
				err    error
			}{result, err}
			return
		}
		received, readErr := io.ReadAll(request.Body)
		closeErr := request.Body.Close()
		if readErr != nil {
			err = readErr
		} else if closeErr != nil {
			err = closeErr
		} else if request.Method != http.MethodPost || request.URL.Path != "/interop" {
			err = fmt.Errorf("unexpected request %s %s", request.Method, request.URL.Path)
		} else if request.Header.Get("Authorization") != "Bearer "+sessionSecret {
			err = errors.New("invalid session secret")
		} else if request.Header.Get("X-Plaintext-Marker") != requestPlaintextMark {
			err = errors.New("missing request marker")
		} else if !bytes.Equal(received, requestBody) {
			err = fmt.Errorf("request body mismatch: %d bytes", len(received))
		}
		if err != nil {
			serverResult <- struct {
				result httpExchangeResult
				err    error
			}{result, err}
			return
		}
		result.received = int64(len(received))
		response := &http.Response{
			StatusCode:    http.StatusOK,
			Status:        "200 OK",
			ProtoMajor:    1,
			ProtoMinor:    1,
			Header:        make(http.Header),
			Body:          io.NopCloser(bytes.NewReader(responseBody)),
			ContentLength: int64(len(responseBody)),
		}
		response.Header.Set("Content-Type", "application/octet-stream")
		response.Header.Set("X-Received-Sha256", hex.EncodeToString(requestHash[:]))
		response.Header.Set("X-Plaintext-Marker", responsePlaintextMark)
		if err = response.Write(serverTLS); err == nil {
			result.sent = int64(len(responseBody))
			err = serverTLS.CloseWrite()
		}
		if err == nil {
			_, err = io.Copy(io.Discard, serverTLS)
		}
		if err == nil {
			err = readWebSocketClose(serverStream, 1000)
		}
		serverResult <- struct {
			result httpExchangeResult
			err    error
		}{result, err}
	}()

	clientTLS := tls.Client(clientStream, pinnedTLSClientConfig(fingerprint))
	_ = clientTLS.SetDeadline(time.Now().Add(30 * time.Second))
	if err := clientTLS.Handshake(); err != nil {
		t.Fatal(err)
	}
	requestURL, _ := url.Parse("https://tunnel.invalid/interop")
	request := &http.Request{
		Method:        http.MethodPost,
		URL:           requestURL,
		Host:          "tunnel.invalid",
		Header:        make(http.Header),
		Body:          io.NopCloser(bytes.NewReader(requestBody)),
		ContentLength: int64(len(requestBody)),
	}
	request.Header.Set("Authorization", "Bearer "+sessionSecret)
	request.Header.Set("Content-Type", "application/octet-stream")
	request.Header.Set("X-Plaintext-Marker", requestPlaintextMark)
	if err := request.Write(clientTLS); err != nil {
		t.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(clientTLS), request)
	if err != nil {
		t.Fatal(err)
	}
	received, readErr := io.ReadAll(response.Body)
	closeErr := response.Body.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}
	if response.StatusCode != http.StatusOK || response.Header.Get("X-Received-Sha256") != hex.EncodeToString(requestHash[:]) || response.Header.Get("X-Plaintext-Marker") != responsePlaintextMark {
		t.Fatalf("unexpected HTTP response: status=%d hash=%q marker=%q", response.StatusCode, response.Header.Get("X-Received-Sha256"), response.Header.Get("X-Plaintext-Marker"))
	}
	if !bytes.Equal(received, responseBody) {
		t.Fatalf("response body mismatch: %d bytes", len(received))
	}
	if err := clientTLS.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, clientTLS); err != nil {
		t.Fatal(err)
	}
	if err := clientStream.ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(1000, ""), time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := readWebSocketClose(clientStream, 1000); err != nil {
		t.Fatal(err)
	}
	server := <-serverResult
	if server.err != nil {
		t.Fatal(server.err)
	}
	return httpExchangeResult{sent: int64(len(requestBody)), received: int64(len(received))}, server.result, tlsWire{
		clientToServer: clientStream.writtenBytes(),
		serverToClient: serverStream.writtenBytes(),
	}
}

func runFingerprintMismatch(t *testing.T, nodeURL, clientTicket, serverTicket string, certificate tls.Certificate, fingerprint [32]byte) tlsWire {
	t.Helper()
	clientStream := dialTunnel(t, nodeURL, clientTicket)
	serverStream := dialTunnel(t, nodeURL, serverTicket)
	waitPaired(t, clientStream)
	waitPaired(t, serverStream)

	var requestSeen atomic.Bool
	serverResult := make(chan error, 1)
	go func() {
		serverTLS := tls.Server(serverStream, tlsServerConfig(certificate))
		_ = serverTLS.SetDeadline(time.Now().Add(10 * time.Second))
		err := serverTLS.Handshake()
		if err == nil {
			requestSeen.Store(true)
			_, err = http.ReadRequest(bufio.NewReader(serverTLS))
		}
		serverResult <- err
	}()

	wrongFingerprint := fingerprint
	wrongFingerprint[0] ^= 1
	clientTLS := tls.Client(clientStream, pinnedTLSClientConfig(wrongFingerprint))
	_ = clientTLS.SetDeadline(time.Now().Add(10 * time.Second))
	err := clientTLS.Handshake()
	var mismatch *fingerprintMismatchError
	if !errors.As(err, &mismatch) {
		t.Fatalf("want typed fingerprint mismatch, got %v", err)
	}
	if err := clientStream.ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(1000, ""), time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := readWebSocketClose(clientStream, 1000); err != nil {
		t.Fatal(err)
	}
	if serverErr := <-serverResult; serverErr == nil {
		t.Fatal("TLS server accepted the rejected client handshake")
	}
	if requestSeen.Load() {
		t.Fatal("HTTP request was sent after fingerprint mismatch")
	}
	return tlsWire{
		clientToServer: clientStream.writtenBytes(),
		serverToClient: serverStream.writtenBytes(),
	}
}

type relayClose struct {
	clientCode int
	serverCode int
}

type localRelayFixture struct {
	nodeURL      string
	clientTicket string
	serverTicket string
	closeCodes   chan relayClose
}

func newLocalRelayFixture(t *testing.T) *localRelayFixture {
	t.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	nodeID := uuid.NewString()
	verifier, err := token.NewVerifier(map[string]ed25519.PublicKey{"test": publicKey}, nodeID)
	if err != nil {
		t.Fatal(err)
	}
	issuer, err := token.NewIssuer("test", privateKey, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	relayServer := relay.NewServer(verifier, nil)
	closeCodes := make(chan relayClose, 1)
	relayServer.SetCloseObserver(func(_ string, clientCode, serverCode int) {
		closeCodes <- relayClose{clientCode: clientCode, serverCode: serverCode}
	})
	httpServer := httptest.NewServer(relayServer.Handler())
	t.Cleanup(func() {
		relayServer.BeginDrain(0)
		httpServer.Close()
	})

	request := token.IssueRequest{
		AccountID:     uuid.NewString(),
		TunnelID:      uuid.NewString(),
		NodeID:        nodeID,
		DeviceID:      uuid.NewString(),
		Side:          "requester",
		ExchangeUntil: time.Now().Add(time.Minute),
		Limits: token.Limits{
			MaxDurationSec: 120,
			IdleSec:        60,
			PairingSec:     10,
			StallSec:       10,
		},
	}
	clientTicket, err := issuer.Issue(request)
	if err != nil {
		t.Fatal(err)
	}
	request.DeviceID = uuid.NewString()
	request.Side = "peer"
	serverTicket, err := issuer.Issue(request)
	if err != nil {
		t.Fatal(err)
	}
	return &localRelayFixture{
		nodeURL:      "ws" + httpServer.URL[4:] + "/tunnel/v1",
		clientTicket: clientTicket.Value,
		serverTicket: serverTicket.Value,
		closeCodes:   closeCodes,
	}
}

func randomSessionSecret(t *testing.T) string {
	t.Helper()
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(secret)
}

func waitRelayClose(t *testing.T, closeCodes <-chan relayClose) relayClose {
	t.Helper()
	select {
	case codes := <-closeCodes:
		return codes
	case <-time.After(5 * time.Second):
		t.Fatal("relay did not report tunnel close")
		return relayClose{}
	}
}

func assertForwardedCiphertext(t *testing.T, wire tlsWire, sessionSecret string, requireMultiMiB bool) {
	t.Helper()
	if requireMultiMiB && (len(wire.clientToServer) <= interopBodyBytes || len(wire.serverToClient) <= interopBodyBytes) {
		t.Fatalf("relay did not forward multi-MiB TLS streams: client=%d server=%d", len(wire.clientToServer), len(wire.serverToClient))
	}
	for _, item := range []struct {
		name string
		data []byte
	}{
		{name: "client-to-server", data: wire.clientToServer},
		{name: "server-to-client", data: wire.serverToClient},
	} {
		for _, plaintext := range [][]byte{
			[]byte(requestPlaintextMark),
			[]byte(responsePlaintextMark),
			[]byte(sessionSecret),
			[]byte("POST /interop HTTP/1.1"),
			[]byte("HTTP/1.1 200 OK"),
		} {
			if bytes.Contains(item.data, plaintext) {
				t.Fatalf("relay observed plaintext in %s: %q", item.name, plaintext)
			}
		}
	}
}

func TestTLS13HTTPOverOpaqueRelay(t *testing.T) {
	t.Run("pinned fingerprint and clean close", func(t *testing.T) {
		fixture := newLocalRelayFixture(t)
		certificate, fingerprint, err := newSelfSignedCertificate()
		if err != nil {
			t.Fatal(err)
		}
		secret := randomSessionSecret(t)
		client, server, wire := runHTTPExchange(t, fixture.nodeURL, fixture.clientTicket, fixture.serverTicket, secret, certificate, fingerprint)
		if client.sent != interopBodyBytes || client.received != interopBodyBytes || server.sent != interopBodyBytes || server.received != interopBodyBytes {
			t.Fatalf("unexpected byte counts: client=%+v server=%+v", client, server)
		}
		codes := waitRelayClose(t, fixture.closeCodes)
		if codes.clientCode != 1000 || codes.serverCode != 1000 {
			t.Fatalf("unclean relay close: %+v", codes)
		}
		assertForwardedCiphertext(t, wire, secret, true)
	})

	t.Run("wrong fingerprint", func(t *testing.T) {
		fixture := newLocalRelayFixture(t)
		certificate, fingerprint, err := newSelfSignedCertificate()
		if err != nil {
			t.Fatal(err)
		}
		wire := runFingerprintMismatch(t, fixture.nodeURL, fixture.clientTicket, fixture.serverTicket, certificate, fingerprint)
		codes := waitRelayClose(t, fixture.closeCodes)
		if codes.clientCode != 1000 || codes.serverCode != 1000 {
			t.Fatalf("unclean relay close after rejected TLS handshake: %+v", codes)
		}
		assertForwardedCiphertext(t, wire, "unused-session-secret", false)
	})
}
