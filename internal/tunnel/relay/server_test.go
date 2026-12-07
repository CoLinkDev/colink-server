package relay

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"

	"colink-server/internal/tunnel/token"
)

type fixture struct {
	t        *testing.T
	server   *Server
	http     *httptest.Server
	key      ed25519.PrivateKey
	base     token.Claims
	verifier *token.Verifier
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	pub, key, _ := ed25519.GenerateKey(nil)
	nodeID := uuid.NewString()
	v, _ := token.NewVerifier(map[string]ed25519.PublicKey{"key": pub}, nodeID)
	s := NewServer(v, nil)
	h := httptest.NewServer(s.Handler())
	f := &fixture{t: t, server: s, http: h, key: key, verifier: v, base: token.Claims{TunnelID: uuid.NewString(), NodeID: nodeID, DeviceID: uuid.NewString(), AcceptanceDeadlineMS: time.Now().Add(time.Minute).UnixMilli(), Limits: token.Limits{MaxDurationSec: 21600, IdleSec: 120, PairingSec: 30, StallSec: 60}, RegisteredClaims: jwt.RegisteredClaims{Issuer: token.IssuerName, Subject: uuid.NewString(), IssuedAt: jwt.NewNumericDate(time.Now()), ExpiresAt: jwt.NewNumericDate(time.Now().Add(30 * time.Second))}}}
	t.Cleanup(func() { s.BeginDrain(0); h.Close() })
	return f
}
func (f *fixture) ticket(side string, change func(*token.Claims)) string {
	c := f.base
	c.ID = uuid.NewString()
	c.Side = side
	if change != nil {
		change(&c)
	}
	j := jwt.NewWithClaims(jwt.SigningMethodEdDSA, c)
	j.Header["kid"] = "key"
	j.Header["typ"] = token.TicketType
	v, err := j.SignedString(f.key)
	if err != nil {
		f.t.Fatal(err)
	}
	return v
}
func (f *fixture) dialTicket(ticket string) (*websocket.Conn, *http.Response, error) {
	return websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(f.http.URL, "http")+"/tunnel/v1", http.Header{"Authorization": []string{"Bearer " + ticket}})
}
func (f *fixture) dial(side string) *websocket.Conn {
	f.t.Helper()
	c, r, err := f.dialTicket(f.ticket(side, nil))
	if err != nil {
		if r != nil {
			r.Body.Close()
		}
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { c.Close() })
	return c
}
func readPaired(t *testing.T, c *websocket.Conn) {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(4 * time.Second))
	kind, data, err := c.ReadMessage()
	if err != nil || kind != websocket.TextMessage || string(data) != `{"type":"paired"}` {
		t.Fatalf("paired: kind=%d payload=%s err=%v", kind, data, err)
	}
}
func expectClose(t *testing.T, c *websocket.Conn, code int) {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		_, _, err := c.ReadMessage()
		if err == nil {
			continue
		}
		var closeErr *websocket.CloseError
		if !errors.As(err, &closeErr) || closeErr.Code != code || closeErr.Text != "" {
			t.Fatalf("want close %d without reason, got %v", code, err)
		}
		return
	}
}
func (f *fixture) pair() (*websocket.Conn, *websocket.Conn) {
	a := f.dial("requester")
	b := f.dial("peer")
	readPaired(f.t, a)
	readPaired(f.t, b)
	return a, b
}

func TestCancellationClosesAndRejects(t *testing.T) {
	f := newFixture(t)
	waiting := f.dial("requester")
	f.server.Cancel(f.base.TunnelID, time.Now().Add(time.Minute))
	expectClose(t, waiting, 4009)
	_, response, err := f.dialTicket(f.ticket("peer", nil))
	if err == nil || response == nil || response.StatusCode != http.StatusConflict {
		t.Fatalf("cancelled tunnel accepted: response=%v err=%v", response, err)
	}
	response.Body.Close()
}

func TestCancellationWinsPairingRace(t *testing.T) {
	f := newFixture(t)
	requester := f.dial("requester")
	peer := f.dial("peer")
	f.server.Cancel(f.base.TunnelID, time.Now().Add(time.Minute))
	expectClose(t, requester, 4009)
	expectClose(t, peer, 4009)
}

func TestPairingAndImmediateData(t *testing.T) {
	f := newFixture(t)
	a := f.dial("requester")
	b := f.dial("peer")
	readPaired(t, a)
	if err := a.WriteMessage(websocket.BinaryMessage, []byte("immediate")); err != nil {
		t.Fatal(err)
	}
	readPaired(t, b)
	_, data, err := b.ReadMessage()
	if err != nil || string(data) != "immediate" {
		t.Fatalf("%s %v", data, err)
	}
}
func TestReplacementAndFailedUpgrade(t *testing.T) {
	f := newFixture(t)
	a := f.dial("requester")
	req, _ := http.NewRequest("GET", f.http.URL+"/tunnel/v1", nil)
	req.Header.Set("Authorization", "Bearer "+f.ticket("requester", nil))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Fatal(resp.StatusCode)
	}
	newA := f.dial("requester")
	expectClose(t, a, 4008)
	b := f.dial("peer")
	readPaired(t, newA)
	readPaired(t, b)
	if err := newA.WriteMessage(websocket.BinaryMessage, []byte("ok")); err != nil {
		t.Fatal(err)
	}
	_, data, err := b.ReadMessage()
	if err != nil || string(data) != "ok" {
		t.Fatal(err)
	}
}
func TestRejectionPrecedenceAndReplay(t *testing.T) {
	f := newFixture(t)
	ticket := f.ticket("requester", nil)
	a, _, err := f.dialTicket(ticket)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	_, r, err := f.dialTicket(ticket)
	if err == nil || r.StatusCode != 401 {
		t.Fatal("replay accepted")
	}
	r.Body.Close()
	b := f.dial("peer")
	readPaired(t, a)
	readPaired(t, b)
	for _, test := range []struct {
		ticket string
		status int
	}{
		{ticket, 409},
		{f.ticket("requester", func(c *token.Claims) {
			c.ExpiresAt = jwt.NewNumericDate(time.Now().Add(-time.Hour))
			c.IssuedAt = jwt.NewNumericDate(time.Now().Add(-2 * time.Hour))
		}), 409},
		{f.ticket("requester", func(c *token.Claims) { c.NodeID = uuid.NewString() }), 401},
	} {
		_, r, err := f.dialTicket(test.ticket)
		if err == nil || r == nil || r.StatusCode != test.status {
			t.Fatalf("want %d got %v %v", test.status, r, err)
		}
		r.Body.Close()
	}
}
func TestProtocolViolations(t *testing.T) {
	for _, kind := range []int{websocket.TextMessage, websocket.BinaryMessage} {
		t.Run(string(rune('0'+kind)), func(t *testing.T) {
			f := newFixture(t)
			a := f.dial("requester")
			a.WriteMessage(kind, []byte("early"))
			expectClose(t, a, 1008)
		})
	}
	t.Run("text after pairing", func(t *testing.T) {
		f := newFixture(t)
		a, b := f.pair()
		a.WriteMessage(websocket.TextMessage, []byte("invalid"))
		expectClose(t, a, 1003)
		expectClose(t, b, 4002)
	})
	t.Run("fragmented oversized message", func(t *testing.T) {
		f := newFixture(t)
		a, b := f.pair()
		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				if _, _, err := b.ReadMessage(); err != nil {
					return
				}
			}
		}()
		written := make(chan struct{})
		go func() {
			defer close(written)
			w, err := a.NextWriter(websocket.BinaryMessage)
			if err != nil {
				return
			}
			for i := 0; i < 20; i++ {
				if _, err = w.Write(make([]byte, 65536)); err != nil {
					break
				}
			}
			_ = w.Close()
		}()
		expectClose(t, a, 1009)
		a.Close()
		<-written
		<-done
	})
}
func TestNormalCloseFlushesDataAndDropsReason(t *testing.T) {
	f := newFixture(t)
	a, b := f.pair()
	payload := bytes.Repeat([]byte("payload"), 100000)
	done := make(chan error, 1)
	go func() {
		for pos := 0; pos < len(payload); {
			end := pos + 65536
			if end > len(payload) {
				end = len(payload)
			}
			if err := a.WriteMessage(websocket.BinaryMessage, payload[pos:end]); err != nil {
				done <- err
				return
			}
			pos = end
		}
		done <- a.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(1000, "private reason"), time.Now().Add(time.Second))
	}()
	var received []byte
	for {
		kind, data, err := b.ReadMessage()
		if err != nil {
			var ce *websocket.CloseError
			if !errors.As(err, &ce) || ce.Code != 1000 || ce.Text != "" {
				t.Fatal(err)
			}
			break
		}
		if kind != websocket.BinaryMessage {
			t.Fatal(kind)
		}
		received = append(received, data...)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(received, payload) {
		t.Fatalf("truncated: %d/%d", len(received), len(payload))
	}
}
func TestClientPrivateCloseAndTombstone(t *testing.T) {
	f := newFixture(t)
	a, b := f.pair()
	a.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(4007, "client reason"), time.Now().Add(time.Second))
	expectClose(t, a, 4007)
	expectClose(t, b, 4002)
	_, r, err := f.dialTicket(f.ticket("requester", nil))
	if err == nil || r.StatusCode != 409 {
		t.Fatal("ended tunnel reopened")
	}
	r.Body.Close()
}
func TestLimitsAndDraining(t *testing.T) {
	for _, test := range []struct {
		name string
		code int
		set  func(*token.Limits)
	}{
		{"idle", 4003, func(l *token.Limits) { l.IdleSec = 1 }},
		{"duration", 4004, func(l *token.Limits) { l.MaxDurationSec = 1 }},
		{"bytes", 4005, func(l *token.Limits) { l.MaxBytes = 1 }},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)
			test.set(&f.base.Limits)
			a, b := f.pair()
			if test.code == 4005 {
				a.WriteMessage(websocket.BinaryMessage, []byte("large"))
			}
			expectClose(t, a, test.code)
			expectClose(t, b, test.code)
		})
	}
	t.Run("draining", func(t *testing.T) {
		f := newFixture(t)
		a, b := f.pair()
		f.server.BeginDrain(100 * time.Millisecond)
		_, r, err := f.dialTicket(f.ticket("requester", func(c *token.Claims) { c.TunnelID = uuid.NewString() }))
		if err == nil || r.StatusCode != 503 {
			t.Fatal("draining accepted new work")
		}
		r.Body.Close()
		a.WriteMessage(websocket.BinaryMessage, []byte("grace"))
		_, data, err := b.ReadMessage()
		if err != nil || string(data) != "grace" {
			t.Fatal(err)
		}
		expectClose(t, a, 4006)
		expectClose(t, b, 4006)
	})
}
func TestPairingDeadlineAndTombstone(t *testing.T) {
	f := newFixture(t)
	f.base.AcceptanceDeadlineMS = time.Now().Add(100 * time.Millisecond).UnixMilli()
	f.base.Limits.PairingSec = 1
	a := f.dial("requester")
	start := time.Now()
	expectClose(t, a, 4001)
	if time.Since(start) < 900*time.Millisecond {
		t.Fatal("waiting did not cover pairingSec")
	}
	_, r, err := f.dialTicket(f.ticket("requester", nil))
	if err == nil || r.StatusCode != 409 {
		t.Fatal("missing tombstone at acceptance deadline")
	}
	r.Body.Close()
}
func TestLivenessTimersReallyPause(t *testing.T) {
	now := time.Now()
	a, b := &connection{}, &connection{}
	a.lastRecvNS.Store(now.Add(-50 * time.Second).UnixNano())
	b.lastRecvNS.Store(now.Add(-50 * time.Second).UnixNano())
	state := &tunnel{requester: a, peer: b, startedAt: now, limits: token.Limits{MaxDurationSec: 21600, IdleSec: 120}}
	state.lastDataNS.Store(now.UnixNano())
	state.beginBlocked()
	state.checkLimits(now)
	if state.terminal.Load() {
		t.Fatal("blocked flow hit liveness timer")
	}
	state.endBlocked()
	state.checkLimits(time.Now())
	if state.terminal.Load() {
		t.Fatal("cleared block did not refresh both liveness clocks")
	}
}
func TestBackpressureHasBoundedMemoryAndStalls(t *testing.T) {
	f := newFixture(t)
	f.base.Limits.StallSec = 1
	a, b := f.pair()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	closed := make(chan error, 1)
	go func() {
		for {
			_, _, err := a.ReadMessage()
			if err != nil {
				closed <- err
				return
			}
		}
	}()
	var wait sync.WaitGroup
	wait.Add(1)
	go func() {
		defer wait.Done()
		chunk := make([]byte, 65536)
		for {
			if a.WriteMessage(websocket.BinaryMessage, chunk) != nil {
				return
			}
		}
	}()
	// b deliberately does not read. The fixed buffer must stop consuming a.
	time.Sleep(1500 * time.Millisecond)
	runtime.GC()
	runtime.ReadMemStats(&after)
	if after.HeapAlloc > before.HeapAlloc+16*1024*1024 {
		t.Fatalf("relay heap grew: %d", after.HeapAlloc-before.HeapAlloc)
	}
	select {
	case err := <-closed:
		var closeErr *websocket.CloseError
		if !errors.As(err, &closeErr) || closeErr.Code != 4007 {
			t.Fatalf("sender close: %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("stalled relay did not terminate")
	}
	a.Close()
	b.Close()
	wait.Wait()
}

// Both devices commonly close at nearly the same time after the end-to-end
// TLS close_notify exchange. Each must still receive the node's close frame
// (1000), never a bare TCP close.
func TestSimultaneousNormalCloseSendsCloseFrameToBoth(t *testing.T) {
	for i := 0; i < 50; i++ {
		f := newFixture(t)
		a, b := f.pair()
		var start sync.WaitGroup
		start.Add(1)
		for _, c := range []*websocket.Conn{a, b} {
			go func(c *websocket.Conn) {
				start.Wait()
				_ = c.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(1000, ""), time.Now().Add(time.Second))
			}(c)
		}
		start.Done()
		expectClose(t, a, 1000)
		expectClose(t, b, 1000)
	}
}
