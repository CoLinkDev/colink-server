package relay

import (
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"colink-server/internal/node"
	"colink-server/internal/tunnel/token"
)

const (
	maxMessageBytes = int64(1 << 20)
	pingInterval    = 15 * time.Second
	livenessTimeout = 45 * time.Second
)

var buffers = sync.Pool{New: func() any { b := make([]byte, 64*1024); return &b }}

type UsageReporter interface{ Report(node.UsageEvent) }

type Server struct {
	verifier      *token.Verifier
	reporter      UsageReporter
	upgrader      websocket.Upgrader
	mu            sync.Mutex
	tunnels       map[string]*tunnel
	tombstones    map[string]time.Time
	draining      atomic.Bool
	active        atomic.Int64
	transferred   atomic.Int64
	usageInterval time.Duration
	closeObserver func(tunnelID string, clientCode, serverCode int)
}

type tunnel struct {
	server             *Server
	id, accountID      string
	acceptance         time.Time
	limits             token.Limits
	mu                 sync.Mutex
	requester, peer    *connection
	paired, ended      bool
	startedAt          time.Time
	lastDataNS         atomic.Int64
	blocked            atomic.Int32
	bytesC2S, bytesS2C atomic.Int64
	terminal           atomic.Bool
	done               chan struct{}
}

type connection struct {
	ws             *websocket.Conn
	side, deviceID string
	parent         *tunnel
	ready          chan struct{}
	readyOnce      sync.Once
	writeMu        sync.Mutex
	replaced       atomic.Bool
	lastRecvNS     atomic.Int64
	closed         atomic.Bool
}

type terminalCause struct {
	kind    causeKind
	code    int
	causing *connection
}
type causeKind int

const (
	causeNormal causeKind = iota
	causeOneSided
	causeTunnel
	causePairingTimeout
)

func NewServer(verifier *token.Verifier, reporter UsageReporter) *Server {
	return &Server{verifier: verifier, reporter: reporter,
		tunnels: make(map[string]*tunnel), tombstones: make(map[string]time.Time), usageInterval: node.UsageInterval,
		upgrader: websocket.Upgrader{ReadBufferSize: 4096, WriteBufferSize: 4096, HandshakeTimeout: 5 * time.Second,
			CheckOrigin: func(*http.Request) bool { return true }}}
}

// SetCloseObserver installs optional diagnostics before serving requests.
// It runs after both close frames have been attempted.
func (s *Server) SetCloseObserver(observer func(tunnelID string, clientCode, serverCode int)) {
	s.closeObserver = observer
}

// SetUsageInterval is configured before serving requests.
func (s *Server) SetUsageInterval(interval time.Duration) {
	if interval > 0 {
		s.usageInterval = interval
	}
}
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/tunnel/v1", s.handle)
	return mux
}
func (s *Server) OpenTunnels() int        { s.mu.Lock(); defer s.mu.Unlock(); return len(s.tunnels) }
func (s *Server) ActiveTunnels() int64    { return s.active.Load() }
func (s *Server) TransferredBytes() int64 { return s.transferred.Load() }
func (s *Server) Draining() bool          { return s.draining.Load() }
func (s *Server) Cancel(tunnelID string, retainUntil time.Time) {
	now := time.Now().UTC()
	if !retainUntil.After(now) {
		retainUntil = now.Add(token.RetentionMargin)
	}
	s.mu.Lock()
	s.cleanupTombstonesLocked(now)
	state := s.tunnels[tunnelID]
	if state == nil {
		if current, ok := s.tombstones[tunnelID]; !ok || retainUntil.After(current) {
			s.tombstones[tunnelID] = retainUntil
		}
		s.mu.Unlock()
		return
	}
	state.mu.Lock()
	if !state.terminal.CompareAndSwap(false, true) {
		state.mu.Unlock()
		s.mu.Unlock()
		return
	}
	state.ended = true
	if current, ok := s.tombstones[tunnelID]; !ok || retainUntil.After(current) {
		s.tombstones[tunnelID] = retainUntil
	}
	state.mu.Unlock()
	s.mu.Unlock()
	state.finish(terminalCause{kind: causeTunnel, code: 4009})
}

func (s *Server) BeginDrain(grace time.Duration) {
	if !s.draining.CompareAndSwap(false, true) {
		return
	}
	time.AfterFunc(grace, func() {
		s.mu.Lock()
		states := make([]*tunnel, 0, len(s.tunnels))
		for _, state := range s.tunnels {
			states = append(states, state)
		}
		s.mu.Unlock()
		for _, state := range states {
			state.terminate(terminalCause{kind: causeTunnel, code: 4006})
		}
	})
}

func reject(w http.ResponseWriter, status int) { http.Error(w, http.StatusText(status), status) }
func (s *Server) handle(w http.ResponseWriter, request *http.Request) {
	value, ok := bearerTicket(request.Header.Get("Authorization"))
	if !ok {
		reject(w, 401)
		return
	}
	claims, err := s.verifier.ParseSigned(value)
	if err != nil {
		reject(w, 401)
		return
	}
	now := time.Now().UTC()
	s.mu.Lock()
	s.cleanupTombstonesLocked(now)
	if _, ended := s.tombstones[claims.TunnelID]; ended {
		s.mu.Unlock()
		reject(w, 409)
		return
	}
	state := s.tunnels[claims.TunnelID]
	if state == nil {
		state = &tunnel{server: s, id: claims.TunnelID, accountID: claims.Subject,
			acceptance: claims.AcceptanceDeadline(), limits: claims.Limits, done: make(chan struct{})}
		s.tunnels[claims.TunnelID] = state
		// Also bound the lifetime of an empty entry after a failed upgrade.
		time.AfterFunc(time.Until(state.acceptance.Add(time.Duration(state.limits.PairingSec)*time.Second)), func() {
			state.mu.Lock()
			empty := !state.paired && state.requester == nil && state.peer == nil
			state.mu.Unlock()
			if empty {
				state.terminate(terminalCause{kind: causePairingTimeout, code: 4001})
			}
		})
	}
	state.mu.Lock()
	s.mu.Unlock()
	if state.paired || state.ended {
		state.mu.Unlock()
		reject(w, 409)
		return
	}
	if err := s.verifier.Accept(claims); err != nil {
		state.mu.Unlock()
		reject(w, 401)
		return
	}
	if s.draining.Load() {
		state.mu.Unlock()
		reject(w, 503)
		return
	}
	// A tunnel's context is fixed at allocation, even if misconfigured issuers disagree.
	if state.accountID != claims.Subject || !state.acceptance.Equal(claims.AcceptanceDeadline()) {
		state.mu.Unlock()
		reject(w, 401)
		return
	}
	wsConn, err := s.upgrader.Upgrade(w, request, nil)
	if err != nil {
		state.mu.Unlock()
		return
	}
	conn := &connection{ws: wsConn, side: claims.Side, deviceID: claims.DeviceID, parent: state, ready: make(chan struct{})}
	conn.lastRecvNS.Store(now.UnixNano())
	var replaced *connection
	if claims.Side == "requester" {
		replaced = state.requester
		state.requester = conn
	} else {
		replaced = state.peer
		state.peer = conn
	}
	if replaced != nil {
		replaced.replaced.Store(true)
	}
	state.limits = token.StricterLimits(state.limits, claims.Limits)
	pairNow := state.requester != nil && state.peer != nil
	if pairNow {
		state.paired = true
		state.startedAt = time.Now().UTC()
		state.lastDataNS.Store(state.startedAt.UnixNano())
		s.active.Add(1)
	}
	deadline := now.Add(time.Duration(claims.Limits.PairingSec) * time.Second)
	if state.acceptance.After(deadline) {
		deadline = state.acceptance
	}
	state.mu.Unlock()
	if replaced != nil {
		replaced.closeWith(4008)
	}
	go conn.readLoop()
	go conn.pingLoop()
	if pairNow {
		go state.startPaired()
	} else {
		state.startWaitingTimer(conn, deadline)
	}
}

func bearerTicket(header string) (string, bool) {
	header = strings.TrimSpace(header)
	if !strings.HasPrefix(header, "Bearer ") {
		return "", false
	}
	value := strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
	return value, value != ""
}
func (s *Server) cleanupTombstonesLocked(now time.Time) {
	for id, until := range s.tombstones {
		if !now.Before(until) {
			delete(s.tombstones, id)
		}
	}
}
func (t *tunnel) startWaitingTimer(conn *connection, deadline time.Time) {
	time.AfterFunc(time.Until(deadline), func() {
		t.mu.Lock()
		if t.paired || t.ended || conn.replaced.Load() {
			t.mu.Unlock()
			return
		}
		// Serialize the deadline against an arriving peer.
		if !t.terminal.CompareAndSwap(false, true) {
			t.mu.Unlock()
			return
		}
		t.ended = true
		t.mu.Unlock()
		t.finish(terminalCause{kind: causePairingTimeout, code: 4001, causing: conn})
	})
}
func (t *tunnel) startPaired() {
	t.mu.Lock()
	if t.ended {
		t.mu.Unlock()
		return
	}
	requester, peer := t.requester, t.peer
	startedAt := t.startedAt
	t.mu.Unlock()
	// The record is paired before either notification. Forwarders wait on the
	// destination's ready channel, so bytes can never overtake its notification.
	if t.server.reporter != nil {
		t.server.reporter.Report(node.UsageEvent{Type: "started", TunnelID: t.id, AccountID: t.accountID, StartedAt: &startedAt})
	}
	go t.monitorLimits()
	for _, conn := range []*connection{requester, peer} {
		if err := conn.writeText([]byte(`{"type":"paired"}`)); err != nil {
			t.terminate(terminalCause{kind: causeOneSided, code: 4002, causing: conn})
			return
		}
		conn.readyOnce.Do(func() { close(conn.ready) })
	}
}
func (c *connection) readLoop() {
	defer func() {
		if c.closed.Load() {
			return
		}
		if c.parent.terminal.Load() {
			c.parent.mu.Lock()
			owned := c.parent.requester == c || c.parent.peer == c
			c.parent.mu.Unlock()
			if owned {
				// finish() is sending this connection's close frame, possibly
				// from another goroutine that has not reached it yet. Closing
				// the socket here would drop that frame (seen as 1006).
				return
			}
		}
		_ = c.ws.Close()
	}()
	c.ws.SetReadLimit(maxMessageBytes)
	c.ws.SetPongHandler(func(string) error { c.markReceived(); return nil })
	c.ws.SetPingHandler(func(data string) error {
		c.markReceived()
		// The read goroutine must not wait behind a stalled data write.
		_ = c.ws.WriteControl(websocket.PongMessage, []byte(data), c.controlDeadline())
		return nil
	})
	// Gorilla's default close handler echoes a peer's reason. Only the first
	// terminal cause below is allowed to choose our close code, with no reason.
	c.ws.SetCloseHandler(func(code int, _ string) error { c.markReceived(); return &websocket.CloseError{Code: code} })
	buffer := buffers.Get().(*[]byte)
	defer buffers.Put(buffer)
	for {
		kind, reader, err := c.ws.NextReader()
		if err != nil {
			c.handleReadError(err)
			return
		}
		c.markReceived()
		c.parent.mu.Lock()
		paired, ended := c.parent.paired, c.parent.ended
		current := c.parent.connectionForSideLocked(c.side) == c
		c.parent.mu.Unlock()
		if ended || !current || c.replaced.Load() {
			return
		}
		if !paired {
			c.parent.terminate(terminalCause{kind: causeOneSided, code: 1008, causing: c})
			return
		}
		if kind != websocket.BinaryMessage {
			c.parent.terminate(terminalCause{kind: causeOneSided, code: 1003, causing: c})
			return
		}
		target := c.parent.otherSide(c)
		select {
		case <-target.ready:
		case <-c.parent.done:
			return
		}
		for {
			n, readErr := reader.Read(*buffer)
			if n > 0 {
				c.markReceived()
				if err := c.forward(target, (*buffer)[:n]); err != nil {
					return
				}
			}
			if readErr == io.EOF {
				break
			}
			if readErr != nil {
				c.handleReadError(readErr)
				return
			}
		}
	}
}
func (c *connection) forward(target *connection, payload []byte) error {
	target.writeMu.Lock()
	c.parent.beginBlocked()
	_ = target.ws.SetWriteDeadline(time.Now().Add(time.Duration(c.parent.limits.StallSec) * time.Second))
	err := target.ws.WriteMessage(websocket.BinaryMessage, payload)
	_ = target.ws.SetWriteDeadline(time.Time{})
	c.parent.endBlocked()
	target.writeMu.Unlock()
	if err != nil {
		code := 4002
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			code = 4007
		}
		if code == 4007 {
			c.parent.terminate(terminalCause{kind: causeTunnel, code: code})
		} else {
			c.parent.terminate(terminalCause{kind: causeOneSided, code: code, causing: target})
		}
		return err
	}
	state := c.parent
	n := int64(len(payload))
	if c.side == "requester" {
		state.bytesC2S.Add(n)
	} else {
		state.bytesS2C.Add(n)
	}
	state.server.transferred.Add(n)
	state.lastDataNS.Store(time.Now().UnixNano())
	if state.limits.MaxBytes > 0 && state.bytesC2S.Load()+state.bytesS2C.Load() > state.limits.MaxBytes {
		state.terminate(terminalCause{kind: causeTunnel, code: 4005})
		return io.ErrShortWrite
	}
	return nil
}
func (c *connection) handleReadError(err error) {
	if c.replaced.Load() {
		return
	}
	c.parent.mu.Lock()
	paired := c.parent.paired
	current := c.parent.connectionForSideLocked(c.side) == c
	if !paired && current {
		if c.side == "requester" {
			c.parent.requester = nil
		} else {
			c.parent.peer = nil
		}
	}
	c.parent.mu.Unlock()
	if !current {
		return
	}
	code := 4002
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) {
		code = closeErr.Code
	}
	if errors.Is(err, websocket.ErrReadLimit) {
		code = 1009
	}
	if !paired {
		// The device may reconnect with a fresh ticket before acceptance ends.
		if code == 1000 {
			c.closeWith(1000)
		}
		return
	}
	if code == 1000 {
		c.parent.terminate(terminalCause{kind: causeNormal, code: code, causing: c})
	} else {
		// 1005/1006/1015 are not legal to put on the wire.
		if code == 1005 || code == 1006 || code == 1015 {
			code = 4002
		}
		c.parent.terminate(terminalCause{kind: causeOneSided, code: code, causing: c})
	}
}
func (c *connection) markReceived() { c.lastRecvNS.Store(time.Now().UnixNano()) }
func (c *connection) controlDeadline() time.Time {
	c.parent.mu.Lock()
	stall := c.parent.limits.StallSec
	c.parent.mu.Unlock()
	return time.Now().Add(time.Duration(stall) * time.Second)
}

func (c *connection) pingLoop() {
	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.parent.done:
			return
		case <-ticker.C:
			if c.closed.Load() || c.replaced.Load() {
				return
			}
			// A control write that cannot obtain the data-write lock is skipped.
			_ = c.ws.WriteControl(websocket.PingMessage, nil, c.controlDeadline())
		}
	}
}
func (t *tunnel) monitorLimits() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	usage := time.NewTicker(t.server.usageInterval)
	defer usage.Stop()
	for {
		select {
		case <-t.done:
			return
		case <-usage.C:
			t.report("usage", 0)
		case now := <-ticker.C:
			t.checkLimits(now)
		}
	}
}
func (t *tunnel) checkLimits(now time.Time) {
	if now.Sub(t.startedAt) >= time.Duration(t.limits.MaxDurationSec)*time.Second {
		t.terminate(terminalCause{kind: causeTunnel, code: 4004})
		return
	}
	if now.Sub(time.Unix(0, t.lastDataNS.Load())) >= time.Duration(t.limits.IdleSec)*time.Second {
		t.terminate(terminalCause{kind: causeTunnel, code: 4003})
		return
	}
	t.mu.Lock()
	if t.blocked.Load() != 0 {
		t.mu.Unlock()
		return
	}
	var dead *connection
	for _, c := range []*connection{t.requester, t.peer} {
		if c != nil && now.Sub(time.Unix(0, c.lastRecvNS.Load())) >= livenessTimeout {
			dead = c
			break
		}
	}
	t.mu.Unlock()
	if dead != nil {
		t.terminate(terminalCause{kind: causeOneSided, code: 4002, causing: dead})
	}
}
func (t *tunnel) beginBlocked() { t.mu.Lock(); t.blocked.Add(1); t.mu.Unlock() }
func (t *tunnel) endBlocked() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.blocked.Add(-1) == 0 {
		now := time.Now().UnixNano()
		if t.requester != nil {
			t.requester.lastRecvNS.Store(now)
		}
		if t.peer != nil {
			t.peer.lastRecvNS.Store(now)
		}
	}
}
func (t *tunnel) otherSide(c *connection) *connection {
	t.mu.Lock()
	defer t.mu.Unlock()
	if c.side == "requester" {
		return t.peer
	}
	return t.requester
}
func (t *tunnel) connectionForSideLocked(side string) *connection {
	if side == "requester" {
		return t.requester
	}
	return t.peer
}
func (t *tunnel) terminate(cause terminalCause) {
	t.mu.Lock()
	if !t.terminal.CompareAndSwap(false, true) {
		t.mu.Unlock()
		return
	}
	t.ended = true
	t.mu.Unlock()
	t.finish(cause)
}
func (t *tunnel) finish(cause terminalCause) {
	close(t.done)
	t.mu.Lock()
	requester, peer, paired := t.requester, t.peer, t.paired
	t.mu.Unlock()
	if paired {
		t.server.active.Add(-1)
	}
	// Snapshot the first terminal cause before closing either socket.
	if paired {
		t.report("ended", cause.code)
	}
	t.server.mu.Lock()
	delete(t.server.tunnels, t.id)
	until := t.acceptance.Add(token.RetentionMargin)
	if current, ok := t.server.tombstones[t.id]; (!ok || until.After(current)) && until.After(time.Now()) {
		t.server.tombstones[t.id] = until
	}
	t.server.mu.Unlock()
	requesterCode, peerCode := cause.code, cause.code
	switch cause.kind {
	case causeNormal:
		requesterCode, peerCode = 1000, 1000
	case causeOneSided:
		if cause.causing == requester {
			peerCode = 4002
		} else {
			requesterCode = 4002
		}
	case causePairingTimeout:
		requesterCode, peerCode = 4001, 4001
	}
	closePair(requester, peer, requesterCode, peerCode)
	if t.server.closeObserver != nil {
		t.server.closeObserver(t.id, requesterCode, peerCode)
	}
}
func (t *tunnel) report(kind string, code int) {
	if t.server.reporter == nil {
		return
	}
	t.mu.Lock()
	startedAt := t.startedAt
	t.mu.Unlock()
	event := node.UsageEvent{Type: kind, TunnelID: t.id, AccountID: t.accountID, StartedAt: &startedAt, BytesClientToServer: t.bytesC2S.Load(), BytesServerToClient: t.bytesS2C.Load(), CloseCode: code}
	if kind == "ended" {
		now := time.Now().UTC()
		event.EndedAt = &now
	}
	t.server.reporter.Report(event)
}
func closePair(client, serverConn *connection, clientCode, serverCode int) {
	var wait sync.WaitGroup
	for _, item := range []struct {
		conn *connection
		code int
	}{{client, clientCode}, {serverConn, serverCode}} {
		if item.conn == nil {
			continue
		}
		wait.Add(1)
		go func(c *connection, code int) { defer wait.Done(); c.closeWith(code) }(item.conn, item.code)
	}
	wait.Wait()
}
func (c *connection) writeText(payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(time.Duration(c.parent.limits.StallSec) * time.Second))
	err := c.ws.WriteMessage(websocket.TextMessage, payload)
	_ = c.ws.SetWriteDeadline(time.Time{})
	return err
}
func (c *connection) closeWith(code int) {
	if !c.closed.CompareAndSwap(false, true) {
		return
	}
	// WriteControl is concurrency-safe and bounded even if a data writer stalls.
	_ = c.ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, ""), time.Now().Add(time.Second))
	// Give the peer time to receive the close before a TCP close with unread
	// inbound bytes can reset the connection (notably on Windows).
	time.AfterFunc(time.Second, func() { _ = c.ws.Close() })
}
