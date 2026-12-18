// ircthing — a self-hosted, always-connected web IRC client.
// Copyright (C) 2026 AlteredParadox
//
// This program is free software: you can redistribute it and/or modify it
// under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or (at your
// option) any later version.
//
// This program is distributed in the hope that it will be useful, but WITHOUT
// ANY WARRANTY; without even the implied warranty of MERCHANTABILITY or
// FITNESS FOR A PARTICULAR PURPOSE. See the GNU Affero General Public License
// for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program. If not, see <https://www.gnu.org/licenses/>.

package irc

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	crand "crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	ircv4 "gopkg.in/irc.v4"
)

// testCfg returns a Config with timings scaled down for tests.
func testCfg(addr string) Config {
	return Config{
		Name:             "testnet",
		Addr:             addr,
		AllowPlaintext:   true,
		Nick:             "AlteredParadox",
		Backoff:          BackoffConfig{Min: 10 * time.Millisecond, Max: 50 * time.Millisecond},
		DialTimeout:      5 * time.Second,
		HandshakeTimeout: 5 * time.Second,
		PingInterval:     5 * time.Second,
		PingTimeout:      time.Second,
		SendBurst:        100, // keep flood protection out of the way
		SendInterval:     time.Millisecond,
	}
}

// srvConn wraps one accepted server-side connection. All helpers run on
// the test goroutine and fail the test on error or 5s of silence.
type srvConn struct {
	t *testing.T
	c net.Conn
	r *ircv4.Reader
	w *ircv4.Writer
}

// listen starts a listener whose accepted connections arrive on the
// returned channel, so tests can script consecutive connections.
func listen(t *testing.T, ln net.Listener) <-chan *srvConn {
	t.Helper()
	conns := make(chan *srvConn, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				close(conns)
				return
			}
			conns <- &srvConn{t: t, c: c, r: ircv4.NewReader(c), w: ircv4.NewWriter(c)}
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return conns
}

func accept(t *testing.T, conns <-chan *srvConn) *srvConn {
	t.Helper()
	select {
	case s, ok := <-conns:
		if !ok {
			t.Fatal("listener closed")
		}
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the client to connect")
		return nil
	}
}

func (s *srvConn) read() *ircv4.Message {
	s.t.Helper()
	s.c.SetReadDeadline(time.Now().Add(5 * time.Second))
	m, err := s.r.ReadMessage()
	if err != nil {
		s.t.Fatalf("server read: %v", err)
	}
	return m
}

// readCmd reads messages, skipping others, until one with the given
// command arrives.
func (s *srvConn) readCmd(cmd string) *ircv4.Message {
	s.t.Helper()
	for {
		if m := s.read(); m.Command == cmd {
			return m
		}
	}
}

func (s *srvConn) send(line string) {
	s.t.Helper()
	if err := s.trySend(line); err != nil {
		s.t.Fatalf("server write %q: %v", line, err)
	}
}

// trySend is send for lines the client may legitimately refuse: it
// returns the write error instead of failing the test.
func (s *srvConn) trySend(line string) error {
	s.c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return s.w.Write(line)
}

// register plays the server side of a minimal CAP + registration
// exchange, ACKing whatever the client requests.
func (s *srvConn) register(nick string) {
	s.t.Helper()
	s.registerCaps(nick, "multi-prefix server-time")
}

func (s *srvConn) registerCaps(nick, lsCaps string) {
	s.t.Helper()
	s.readCmd("USER") // client sends CAP LS, [PASS,] NICK, USER
	s.send("CAP * LS :" + lsCaps)
	for {
		m := s.readCmd("CAP")
		switch m.Param(0) {
		case "REQ":
			s.send("CAP " + nick + " ACK :" + m.Trailing())
		case "END":
			s.send(":irc.test 001 " + nick + " :Welcome to the test network " + nick)
			return
		}
	}
}

// registerExternal plays the server side of a SASL EXTERNAL exchange.
func (s *srvConn) registerExternal(nick string) {
	s.t.Helper()
	s.readCmd("USER")
	s.send("CAP * LS :sasl=EXTERNAL")
	req := s.readCmd("CAP") // CAP REQ :sasl
	s.send("CAP " + nick + " ACK :" + req.Trailing())
	if m := s.readCmd("AUTHENTICATE"); m.Param(0) != "EXTERNAL" {
		s.t.Fatalf("AUTHENTICATE %q, want EXTERNAL", m.Param(0))
	}
	s.send("AUTHENTICATE +")
	if m := s.readCmd("AUTHENTICATE"); m.Param(0) != "+" {
		s.t.Fatalf("EXTERNAL response = %q, want + (empty)", m.Param(0))
	}
	s.send(":irc.test 903 " + nick + " :SASL successful")
	s.readCmd("CAP") // CAP END
	s.send(":irc.test 001 " + nick + " :Welcome " + nick)
}

// startManager runs the manager in the background for the whole test.
func startManager(t *testing.T, cfg Config) *Manager {
	t.Helper()
	m, err := NewManager(cfg)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Run did not return after cancel")
		}
	})
	return m
}

// waitState drains events until the wanted state change arrives.
func waitState(t *testing.T, m *Manager, want State) Event {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev := <-m.Events():
			if ev.Kind == EventState && ev.State == want {
				return ev
			}
		case <-timeout:
			t.Fatalf("timed out waiting for state %v", want)
		}
	}
}

func TestManagerRegistersRespondsAndReconnects(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))

	// First connection: registration completes.
	s := accept(t, conns)
	s.register("AlteredParadox")
	ev := waitState(t, m, StateRegistered)
	if ev.Network != "testnet" {
		t.Fatalf("event network = %q, want testnet", ev.Network)
	}

	// Server PING is answered with a matching PONG.
	s.send("PING :abc123")
	if pong := s.readCmd("PONG"); pong.Param(0) != "abc123" {
		t.Fatalf("PONG param = %q, want abc123", pong.Param(0))
	}

	// Server messages surface as events.
	s.send(":nick!u@h PRIVMSG #chan :hello there")
	waitPrivmsg := func() *ircv4.Message {
		timeout := time.After(5 * time.Second)
		for {
			select {
			case ev := <-m.Events():
				if ev.Kind == EventMessage && ev.Msg.Command == "PRIVMSG" {
					return ev.Msg
				}
			case <-timeout:
				t.Fatal("timed out waiting for PRIVMSG event")
			}
		}
	}
	if got := waitPrivmsg(); got.Trailing() != "hello there" {
		t.Fatalf("PRIVMSG trailing = %q", got.Trailing())
	}

	// Dropping the connection triggers a reconnect that registers again.
	s.c.Close()
	waitState(t, m, StateDisconnected)
	s2 := accept(t, conns)
	s2.register("AlteredParadox")
	waitState(t, m, StateRegistered)
}

// A small ISUPPORT LINELEN advertised on one connection must not leak into
// the next connection's registration: the reset now runs before register(),
// so a reconnect always handshakes against the default limit. Without it a
// stale small LINELEN failed the handshake lines and bricked reconnects.
func TestReconnectClearsStaleLineLen(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))

	// First connection registers, then advertises a raised LINELEN (a value
	// the floor honors — a tiny one would be clamped to the default and
	// never go live; see TestLineLenFloor).
	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)
	s.send(":irc.test 005 AlteredParadox LINELEN=1024 :are supported by this server")
	// Poll until the manager has applied it, so the stale value is really
	// live at reconnect time (otherwise the test could pass vacuously).
	deadline := time.Now().Add(2 * time.Second)
	for m.lineLen() != 1024 {
		if time.Now().After(deadline) {
			t.Fatal("LINELEN=1024 never applied")
		}
		time.Sleep(2 * time.Millisecond)
	}

	// Drop; the reconnect must reset ISUPPORT and register again at the
	// default, not carry the stale limit forward.
	s.c.Close()
	waitState(t, m, StateDisconnected)
	s2 := accept(t, conns)
	s2.register("AlteredParadox")
	waitState(t, m, StateRegistered)
	if m.lineLen() != defaultLineLen {
		t.Fatalf("stale LINELEN after reconnect: %d, want %d", m.lineLen(), defaultLineLen)
	}
}

// A hostile server must not be able to shrink the outbound line limit below
// the RFC 1459 default (which would reject even a mandatory PONG and pin the
// network in a tight reconnect loop); a legitimate raise is honored.
func TestLineLenFloor(t *testing.T) {
	m, err := NewManager(Config{Addr: "x:1", Nick: "n", AllowPlaintext: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := m.lineLen(); got != defaultLineLen {
		t.Fatalf("default lineLen = %d, want %d", got, defaultLineLen)
	}
	m.isup.applyToken("LINELEN", "1")
	if got := m.lineLen(); got != defaultLineLen {
		t.Fatalf("LINELEN=1 -> %d, want floored to %d", got, defaultLineLen)
	}
	m.isup.applyToken("LINELEN", "1024")
	if got := m.lineLen(); got != 1024 {
		t.Fatalf("LINELEN=1024 -> %d, want 1024 (raise honored)", got)
	}
}

func TestManagerSend(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))

	if err := m.Send(newMsg("PRIVMSG", "#chan", "too early")); err != ErrNotConnected {
		t.Fatalf("Send before registration = %v, want ErrNotConnected", err)
	}

	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)

	if err := m.Send(newMsg("PRIVMSG", "#chan", "hello world")); err != nil {
		t.Fatalf("Send: %v", err)
	}
	got := s.readCmd("PRIVMSG")
	if got.Param(0) != "#chan" || got.Trailing() != "hello world" {
		t.Fatalf("server saw %q", got.String())
	}
}

func TestManagerKeepaliveTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)

	cfg := testCfg(ln.Addr().String())
	cfg.PingInterval = 100 * time.Millisecond
	cfg.PingTimeout = 100 * time.Millisecond
	m := startManager(t, cfg)

	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)

	// Silence: the client must probe with PING, and when the server does
	// not answer, declare the connection dead.
	if ping := s.readCmd("PING"); ping.Param(0) == "" {
		t.Fatal("keepalive PING has no token")
	}
	ev := waitState(t, m, StateDisconnected)
	if ev.Err == nil || !strings.Contains(ev.Err.Error(), "ping timeout") {
		t.Fatalf("disconnect error = %v, want ping timeout", ev.Err)
	}
}

func TestManagerKeepaliveAnswered(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)

	cfg := testCfg(ln.Addr().String())
	cfg.PingInterval = 100 * time.Millisecond
	cfg.PingTimeout = 5 * time.Second
	m := startManager(t, cfg)

	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)

	// Answering the keepalive keeps the connection alive across several
	// idle periods.
	for i := 0; i < 3; i++ {
		ping := s.readCmd("PING")
		s.send("PONG :" + ping.Param(0))
	}
	select {
	case ev := <-m.Events():
		if ev.Kind == EventState && ev.State == StateDisconnected {
			t.Fatalf("unexpected disconnect: %v", ev.Err)
		}
	default:
	}
}

func TestManagerAutojoinsAfterRegistration(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	cfg := testCfg(ln.Addr().String())
	cfg.Channels = []string{"#go", "#linux"}
	m := startManager(t, cfg)

	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)
	for _, want := range cfg.Channels {
		if got := s.readCmd("JOIN").Param(0); got != want {
			t.Fatalf("JOIN %q, want %q", got, want)
		}
	}

	// Channels are re-joined after a reconnect.
	s.c.Close()
	s2 := accept(t, conns)
	s2.register("AlteredParadox")
	if got := s2.readCmd("JOIN").Param(0); got != "#go" {
		t.Fatalf("JOIN after reconnect = %q, want #go", got)
	}
}

// A read-loop failure must tear down the whole connection scope — including
// the paced rejoin producer. A protocol-fatal line arriving while rejoin
// JOINs are still trickling through the flood limiter must reconnect
// promptly, not after every remaining JOIN has been paced out (which took
// ~2s per channel: over two hours at the 4,096-channel cap).
func TestReadFailureStopsPacedRejoins(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	cfg := testCfg(ln.Addr().String())
	// Slow pacing, with more channels than the 16-entry internal queue plus
	// the token burst can absorb, so the producer actually blocks mid-drain:
	// the ~24 JOINs it cannot enqueue would pace out at 400ms each (~10s) —
	// past accept's 5s deadline — so the old wait-for-the-producer behavior
	// fails this test.
	cfg.SendBurst = 8
	cfg.SendInterval = 400 * time.Millisecond
	for i := 0; i < 48; i++ {
		cfg.Channels = append(cfg.Channels, "#ch"+strconv.Itoa(i))
	}
	m := startManager(t, cfg)

	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)
	s.readCmd("JOIN") // the producer is running

	// An application-level fatal (server-set nick over the authoritative
	// cap) makes serveLoop return while the socket stays open and writable.
	s.send(":AlteredParadox!u@h NICK :" + strings.Repeat("n", maxAuthoritativeNickBytes+1))

	// The reconnect must arrive long before the remaining JOINs could have
	// been paced out.
	s2 := accept(t, conns)
	s2.register("AlteredParadox")
	waitState(t, m, StateRegistered)
}

func TestManagerRejoinsRuntimeChannels(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	cfg := testCfg(ln.Addr().String())
	cfg.Channels = []string{"#cfg"}
	m := startManager(t, cfg)

	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)
	if got := s.readCmd("JOIN").Param(0); got != "#cfg" {
		t.Fatalf("configured join = %q", got)
	}

	// Server echoes our runtime JOIN and a later PART of the configured
	// channel; NAMES fills the roster.
	s.send(":AlteredParadox!u@h JOIN #dyn")
	s.send(":srv 353 AlteredParadox = #dyn :@AlteredParadox alice")
	s.send(":srv 366 AlteredParadox #dyn :end")
	s.send(":AlteredParadox!u@h PART #cfg")

	// Roster reflects membership.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, members, ok := m.Channel("#dyn"); ok && len(members) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("roster never saw #dyn members")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Reconnect: the runtime join persists, the parted channel does not,
	// and stale roster state is gone.
	s.c.Close()
	waitState(t, m, StateDisconnected)
	if _, _, ok := m.Channel("#dyn"); ok {
		t.Fatal("roster kept state across disconnect")
	}
	s2 := accept(t, conns)
	s2.register("AlteredParadox")
	if got := s2.readCmd("JOIN").Param(0); got != "#dyn" {
		t.Fatalf("rejoin = %q, want #dyn", got)
	}
	s2.c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if msg, err := s2.r.ReadMessage(); err == nil && msg.Command == "JOIN" {
		t.Fatalf("unexpected second join: %s", msg.String())
	}
}

func TestManagerCapsAndNotify(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))

	s := accept(t, conns)
	s.register("AlteredParadox") // offers + ACKs multi-prefix, server-time
	waitState(t, m, StateRegistered)
	if !m.CapEnabled("multi-prefix") || !m.CapEnabled("server-time") {
		t.Fatal("negotiated caps not recorded")
	}
	if m.CapEnabled("away-notify") {
		t.Fatal("unoffered cap reported enabled")
	}

	// cap-notify NEW: the client requests the wanted new cap; ACK
	// enables it. DEL disables.
	s.send("CAP AlteredParadox NEW :away-notify example/unwanted")
	req := s.readCmd("CAP")
	if req.Param(0) != "REQ" || req.Trailing() != "away-notify" {
		t.Fatalf("REQ after NEW = %q", req.String())
	}
	s.send("CAP AlteredParadox ACK :away-notify")
	deadline := time.Now().Add(5 * time.Second)
	for !m.CapEnabled("away-notify") {
		if time.Now().After(deadline) {
			t.Fatal("away-notify never enabled after ACK")
		}
		time.Sleep(5 * time.Millisecond)
	}
	s.send("CAP AlteredParadox DEL :server-time")
	for m.CapEnabled("server-time") {
		if time.Now().After(deadline) {
			t.Fatal("server-time never disabled after DEL")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// A valued NEW: the value from the announcement is published once
	// the capability is ACKed (the ACK itself carries only the name),
	// and a DEL drops it again.
	s.send(`CAP AlteredParadox NEW :draft/multiline=max-bytes=4096,max-lines=4`)
	if req := s.readCmd("CAP"); req.Trailing() != "draft/multiline" {
		t.Fatalf("REQ after valued NEW = %q", req.String())
	}
	s.send("CAP AlteredParadox ACK :draft/multiline")
	for m.CapValue("draft/multiline") != "max-bytes=4096,max-lines=4" {
		if time.Now().After(deadline) {
			t.Fatalf("value never published after ACK (got %q)", m.CapValue("draft/multiline"))
		}
		time.Sleep(5 * time.Millisecond)
	}
	s.send("CAP AlteredParadox DEL :draft/multiline")
	for m.CapValue("draft/multiline") != "" || m.CapEnabled("draft/multiline") {
		if time.Now().After(deadline) {
			t.Fatal("value/cap never dropped after DEL")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestManagerMonitor(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))
	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)
	s.send(":irc.test 005 AlteredParadox MONITOR=3 :are supported by this server")
	deadline := time.Now().Add(5 * time.Second)
	for m.monitorLimit() != 3 {
		if time.Now().After(deadline) {
			t.Fatal("005 MONITOR never applied")
		}
		time.Sleep(2 * time.Millisecond)
	}

	// First reconcile with 4 desired at limit 3: pure additions (a fresh
	// connection's server list is empty, so NO MONITOR C flicker), clamped to
	// the first three.
	if err := m.ReconcileMonitored([]string{"a", "b", "c", "d"}); err != nil {
		t.Fatal(err)
	}
	if add := s.readCmd("MONITOR"); add.Param(0) != "+" || add.Param(1) != "a,b,c" {
		t.Fatalf("MONITOR + = %q, want a,b,c (clamped, no C on a fresh conn)", add.String())
	}

	// Removing "a" (reconcile to [b,c,d]) both drops a AND PROMOTES d — the
	// previously-overflowed buddy fills the freed slot on the same call.
	if err := m.ReconcileMonitored([]string{"b", "c", "d"}); err != nil {
		t.Fatal(err)
	}
	if rem := s.readCmd("MONITOR"); rem.Param(0) != "-" || rem.Param(1) != "a" {
		t.Fatalf("removal = %q, want -a", rem.String())
	}
	if promote := s.readCmd("MONITOR"); promote.Param(0) != "+" || promote.Param(1) != "d" {
		t.Fatalf("promotion = %q, want +d (overflow promoted into the freed slot)", promote.String())
	}

	// Reconciling the SAME list is a no-op (in sync) — no wire traffic. Prove
	// it: the only command after is the -b from the next real change.
	if err := m.ReconcileMonitored([]string{"b", "c", "d"}); err != nil {
		t.Fatal(err)
	}
	if err := m.ReconcileMonitored([]string{"c", "d"}); err != nil {
		t.Fatal(err)
	}
	if got := s.readCmd("MONITOR"); got.Param(0) != "-" || got.Param(1) != "b" {
		t.Fatalf("MONITOR = %q; the idempotent reconcile leaked", got.String())
	}
}

// A 734 (list full) records the server's real capacity and authoritatively
// clears+rebuilds the list. Uses an UNADVERTISED limit (MONITOR with no number)
// so the client doesn't clamp and actually sends the adds the server then
// rejects.
func TestManagerMonitorRejected(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))
	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)
	s.send(":irc.test 005 AlteredParadox MONITOR :are supported by this server")
	deadline := time.Now().Add(5 * time.Second)
	for !m.monitorAdvertised() {
		if time.Now().After(deadline) {
			t.Fatal("005 MONITOR never applied")
		}
		time.Sleep(2 * time.Millisecond)
	}

	if err := m.ReconcileMonitored([]string{"full1", "full2"}); err != nil {
		t.Fatal(err)
	}
	if add := s.readCmd("MONITOR"); add.Param(0) != "+" || add.Param(1) != "full1,full2" {
		t.Fatalf("initial add = %q", add.String())
	}
	gen := m.monGen.Load()

	// A 734 from a SUPERSEDED connection (wrong gen) is ignored — it must not
	// install its limit or drop a nick from the current connection.
	if err := m.MonitorRejected([]string{"full1"}, 1, gen-1, []string{"full1", "full2"}); err != nil {
		t.Fatal(err)
	}

	// The real 734: full2 rejected, authoritative cap 1. The manager cannot know
	// whether a delayed numeric still describes current server state, so it
	// clears and rebuilds the desired list at the learned cap.
	if err := m.MonitorRejected([]string{"full2"}, 1, gen, []string{"full1", "full2"}); err != nil {
		t.Fatal(err)
	}
	if clear := s.readCmd("MONITOR"); clear.Param(0) != "C" {
		t.Fatalf("MONITOR recovery = %q, want C", clear.String())
	}
	if add := s.readCmd("MONITOR"); add.Param(0) != "+" || add.Param(1) != "full1" {
		t.Fatalf("MONITOR recovery = %q, want +full1 (clamped to learned cap)", add.String())
	}

	// A same-cap repeat is stale after the authoritative rebuild. It must not
	// delete full1 locally or enqueue another C/add pair; the next wire command
	// must therefore be the real removal below.
	if err := m.MonitorRejected([]string{"full1"}, 1, gen, []string{"full1", "full2"}); err != nil {
		t.Fatal(err)
	}
	if err := m.ReconcileMonitored([]string{}); err != nil {
		t.Fatal(err)
	}
	if got := s.readCmd("MONITOR"); got.Param(0) != "-" || got.Param(1) != "full1" {
		t.Fatalf("MONITOR = %q; stale/wrong-gen 734 changed recovered state", got.String())
	}
}

func TestManagerLazyNames(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))

	s := accept(t, conns)
	s.registerCaps("AlteredParadox", "no-implicit-names")
	waitState(t, m, StateRegistered)

	// First request for a channel sends NAMES; a repeat is deduped.
	m.EnsureNames("#go")
	if got := s.readCmd("NAMES").Param(0); got != "#go" {
		t.Fatalf("NAMES target = %q", got)
	}
	m.EnsureNames("#go")
	m.EnsureNames("#other")
	if got := s.readCmd("NAMES").Param(0); got != "#other" {
		t.Fatalf("second NAMES = %q (dedup failed?)", got)
	}

	// A reconnect clears the requested set, so NAMES is re-sent.
	s.c.Close()
	waitState(t, m, StateDisconnected)
	s2 := accept(t, conns)
	s2.registerCaps("AlteredParadox", "no-implicit-names")
	waitState(t, m, StateRegistered)
	m.EnsureNames("#go")
	if got := s2.readCmd("NAMES").Param(0); got != "#go" {
		t.Fatalf("NAMES after reconnect = %q", got)
	}
}

func TestManagerEnsureNamesNoopWithoutCap(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))
	s := accept(t, conns)
	s.register("AlteredParadox") // does not offer no-implicit-names
	waitState(t, m, StateRegistered)

	m.EnsureNames("#go")
	// A marker must be next on the wire — no NAMES was sent.
	if err := m.Send(newMsg("PRIVMSG", "#go", "marker")); err != nil {
		t.Fatal(err)
	}
	if got := s.read(); got.Command != "PRIVMSG" {
		t.Fatalf("expected marker, got %q", got.String())
	}
}

func TestManagerRequestsChatHistory(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))

	s := accept(t, conns)
	s.registerCaps("AlteredParadox", "batch server-time message-tags draft/chathistory draft/event-playback")
	waitState(t, m, StateRegistered)
	s.send(":irc.test 005 AlteredParadox CHATHISTORY=50 MSGREFTYPES=msgid,timestamp :are supported by this server")

	// The limit clamps to the server's advertised maximum once 005 lands.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if v, ok := m.isup.Raw("CHATHISTORY"); ok && v == "50" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("005 never applied")
		}
		time.Sleep(2 * time.Millisecond)
	}
	since := int64(1752570000000)

	// With a msgid and MSGREFTYPES support, the precise selector wins
	// (a timestamp selector loses same-millisecond messages).
	m.RequestChatHistory("#go", HistoryAnchor{Ms: since, MsgID: "abc123"})
	got := s.readCmd("CHATHISTORY")
	if got.Param(0) != "AFTER" || got.Param(1) != "#go" ||
		got.Param(2) != "msgid=abc123" || got.Param(3) != "50" {
		t.Fatalf("wire = %q", got.String())
	}

	// Without a msgid the timestamp selector is used.
	m.RequestChatHistory("#go", HistoryAnchor{Ms: since})
	got = s.readCmd("CHATHISTORY")
	wantTS := time.UnixMilli(since).UTC().Format("2006-01-02T15:04:05.000Z")
	if got.Param(2) != "timestamp="+wantTS {
		t.Fatalf("wire = %q", got.String())
	}

	// A message from a leap second: paged from by its own time, in both
	// directions — unless it has a msgid, which is still the exact cursor.
	leap := HistoryAnchor{Ms: time.Date(2016, 12, 31, 23, 59, 59, 999_000_000, time.UTC).UnixMilli(), Leap: true, LeapMilli: 419}
	m.RequestChatHistory("#go", leap)
	if got = s.readCmd("CHATHISTORY"); got.Param(0) != "AFTER" || got.Param(2) != "timestamp=2016-12-31T23:59:60.419Z" {
		t.Fatalf("leap second, AFTER: wire = %q", got.String())
	}
	m.RequestHistoryBefore("#go", leap)
	if got = s.readCmd("CHATHISTORY"); got.Param(0) != "BEFORE" || got.Param(2) != "timestamp=2016-12-31T23:59:60.419Z" {
		t.Fatalf("leap second, BEFORE: wire = %q", got.String())
	}
	leap.MsgID = "abc123"
	m.RequestChatHistory("#go", leap)
	if got = s.readCmd("CHATHISTORY"); got.Param(2) != "msgid=abc123" {
		t.Fatalf("leap second with a msgid: wire = %q", got.String())
	}
}

// A server that omits MSGREFTYPES entirely must still get the msgid selector: the
// chathistory spec says a missing token means both timestamp and msgid are
// supported. Only an explicit list without "msgid" forces the timestamp fallback.
func TestManagerChatHistoryMsgidWithoutMsgRefTypes(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))

	s := accept(t, conns)
	s.registerCaps("AlteredParadox", "batch server-time message-tags draft/chathistory")
	waitState(t, m, StateRegistered)
	// CHATHISTORY advertised, but NO MSGREFTYPES token.
	s.send(":irc.test 005 AlteredParadox CHATHISTORY=50 :are supported by this server")

	deadline := time.Now().Add(5 * time.Second)
	for {
		if v, ok := m.isup.Raw("CHATHISTORY"); ok && v == "50" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("005 never applied")
		}
		time.Sleep(2 * time.Millisecond)
	}

	m.RequestChatHistory("#go", HistoryAnchor{Ms: 1752570000000, MsgID: "abc123"})
	got := s.readCmd("CHATHISTORY")
	if got.Param(2) != "msgid=abc123" {
		t.Fatalf("absent MSGREFTYPES should still use msgid selector; wire = %q", got.String())
	}
}

func TestManagerChatHistoryWithoutCapIsNoop(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))
	s := accept(t, conns)
	s.register("AlteredParadox") // no chathistory in LS
	waitState(t, m, StateRegistered)

	m.RequestChatHistory("#go", HistoryAnchor{Ms: 1000, MsgID: "x"})
	// A marker message must be the next thing on the wire.
	if err := m.Send(newMsg("PRIVMSG", "#go", "marker")); err != nil {
		t.Fatal(err)
	}
	if got := s.read(); got.Command != "PRIVMSG" {
		t.Fatalf("expected marker PRIVMSG, got %q", got.String())
	}
}

func TestManagerPlaybackDoesNotTouchLiveState(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))
	s := accept(t, conns)
	s.registerCaps("AlteredParadox", "batch draft/chathistory draft/event-playback")
	waitState(t, m, StateRegistered)

	s.send(":AlteredParadox!u@h JOIN #go")
	s.send(":srv 353 AlteredParadox = #go :AlteredParadox")
	s.send(":srv 366 AlteredParadox #go :end")
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, members, ok := m.Channel("#go"); ok && len(members) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("never joined #go")
		}
		time.Sleep(2 * time.Millisecond)
	}

	// Replayed JOIN/NICK inside a chathistory batch must not alter the
	// roster or our own nick.
	s.send(":irc.test BATCH +r1 chathistory #go")
	s.send("@batch=r1 :ghost!u@h JOIN #go")
	s.send("@batch=r1 :AlteredParadox!u@h NICK ghost2")
	s.send(":irc.test BATCH -r1")
	// A live JOIN after the batch still lands (and proves processing).
	s.send(":carol!u@h JOIN #go")
	for {
		_, members, _ := m.Channel("#go")
		if len(members) == 2 {
			if members[0].Nick != "AlteredParadox" || members[1].Nick != "carol" {
				t.Fatalf("members = %v", members)
			}
			break
		}
		if len(members) > 2 {
			t.Fatalf("playback polluted the roster: %v", members)
		}
		if time.Now().After(deadline) {
			t.Fatal("live JOIN never applied")
		}
		time.Sleep(2 * time.Millisecond)
	}
	if m.Nick() != "AlteredParadox" {
		t.Fatalf("playback NICK changed our nick to %q", m.Nick())
	}
}

func TestManagerAppliesISupport(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))

	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)

	// Defaults before 005.
	if !m.IsChannel("&local") || m.ChanTypes() != "#&" {
		t.Fatal("defaults wrong before 005")
	}
	s.send(":irc.test 005 AlteredParadox CHANTYPES=# PREFIX=(qaohv)~&@%+ CASEMAPPING=ascii :are supported by this server")
	deadline := time.Now().Add(5 * time.Second)
	for m.IsChannel("&local") {
		if time.Now().After(deadline) {
			t.Fatal("005 CHANTYPES never applied")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if m.ChanTypes() != "#" {
		t.Fatalf("ChanTypes = %q", m.ChanTypes())
	}

	// The roster consumes the advertised PREFIX for NAMES parsing.
	s.send(":AlteredParadox!u@h JOIN #x")
	s.send(":srv 353 AlteredParadox = #x :~boss AlteredParadox")
	s.send(":srv 366 AlteredParadox #x :end")
	for {
		if _, members, ok := m.Channel("#x"); ok && len(members) == 2 {
			if members[1].Nick != "boss" || members[1].Prefix != "~" {
				t.Fatalf("members = %v", members)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("roster never applied 005 PREFIX")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// A reconnect resets ISUPPORT to defaults until the new 005.
	s.c.Close()
	waitState(t, m, StateDisconnected)
	s2 := accept(t, conns)
	s2.register("AlteredParadox")
	waitState(t, m, StateRegistered)
	if !m.IsChannel("&local") {
		t.Fatal("ISUPPORT not reset on reconnect")
	}
}

func TestManagerTracksNick(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))

	if m.Nick() != "" {
		t.Fatalf("Nick before registration = %q", m.Nick())
	}
	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)
	if m.Nick() != "AlteredParadox" {
		t.Fatalf("Nick = %q, want AlteredParadox", m.Nick())
	}

	// Our own nick change (as echoed by the server) is tracked;
	// someone else's is not.
	s.send(":carol!u@h NICK :carola")
	s.send(":AlteredParadox!u@h NICK :AlteredParadox2")
	deadline := time.Now().Add(5 * time.Second)
	for m.Nick() != "AlteredParadox2" {
		if time.Now().After(deadline) {
			t.Fatalf("Nick = %q, want AlteredParadox2", m.Nick())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestManagerTLS(t *testing.T) {
	cert, pool := selfSignedCert(t)
	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := tls.NewListener(tcpLn, &tls.Config{Certificates: []tls.Certificate{cert}})
	conns := listen(t, ln)

	cfg := testCfg(tcpLn.Addr().String())
	cfg.AllowPlaintext = false
	cfg.TLS = true
	cfg.TLSConfig = &tls.Config{RootCAs: pool}
	m := startManager(t, cfg)

	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)
}

// TestManagerPresentsClientCert verifies the SASL EXTERNAL prerequisite:
// a configured TLS client certificate is presented to the server during
// the handshake (the server then matches its fingerprint to an account).
func TestManagerPresentsClientCert(t *testing.T) {
	serverCert, pool := selfSignedCert(t)
	clientCert, _ := selfSignedCert(t)

	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gotCert := make(chan bool, 1)
	ln := tls.NewListener(tcpLn, &tls.Config{
		Certificates: []tls.Certificate{serverCert},
		ClientAuth:   tls.RequestClientCert,
		VerifyConnection: func(cs tls.ConnectionState) error {
			select {
			case gotCert <- len(cs.PeerCertificates) > 0:
			default:
			}
			return nil
		},
	})
	conns := listen(t, ln)

	cfg := testCfg(tcpLn.Addr().String())
	cfg.AllowPlaintext = false
	cfg.TLS = true
	cfg.TLSConfig = &tls.Config{RootCAs: pool, Certificates: []tls.Certificate{clientCert}}
	cfg.SASL = &SASLConfig{Mechanism: "EXTERNAL"}
	m := startManager(t, cfg)

	s := accept(t, conns)
	// Server offers EXTERNAL; the client authenticates with an empty
	// response proven by the presented certificate.
	s.registerExternal("AlteredParadox")
	waitState(t, m, StateRegistered)

	select {
	case ok := <-gotCert:
		if !ok {
			t.Fatal("server did not receive a client certificate")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("TLS never completed")
	}
}

func TestNewManagerRejectsBadConfig(t *testing.T) {
	cases := []struct {
		name   string
		cfg    Config
		errSub string
	}{
		{"missing addr", Config{Nick: "n", AllowPlaintext: true}, "Addr"},
		{"missing nick", Config{Addr: "x:1", AllowPlaintext: true}, "Nick"},
		{"plaintext without opt-in", Config{Addr: "x:1", Nick: "n"}, "AllowPlaintext"},
		{"sasl without login", Config{Addr: "x:1", Nick: "n", TLS: true, SASL: &SASLConfig{Password: "p"}}, "login"},
		{"explicit EXTERNAL without TLS", Config{Addr: "x:1", Nick: "n", AllowPlaintext: true, SASL: &SASLConfig{Mechanism: "EXTERNAL"}}, "EXTERNAL requires"},
		// Auto-select: empty mechanism + empty password resolves to EXTERNAL,
		// which must still be caught by the TLS requirement (would otherwise
		// reconnect-loop against a server rejecting AUTHENTICATE EXTERNAL).
		{"auto EXTERNAL without TLS", Config{Addr: "x:1", Nick: "n", AllowPlaintext: true, SASL: &SASLConfig{Login: "acct"}}, "EXTERNAL requires"},
		{"unsupported SASL mechanism", Config{Addr: "x:1", Nick: "n", TLS: true, SASL: &SASLConfig{Mechanism: "OAUTHBEARER", Login: "a", Password: "p"}}, "unsupported SASL mechanism"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewManager(tc.cfg)
			if err == nil || !strings.Contains(err.Error(), tc.errSub) {
				t.Fatalf("err = %v, want containing %q", err, tc.errSub)
			}
		})
	}
}

// A SASL config that auto-selects EXTERNAL (empty mechanism + empty
// password) over TLS is valid.
func TestAutoExternalOverTLSAccepted(t *testing.T) {
	if _, err := NewManager(Config{
		Addr: "x:1", Nick: "n", TLS: true, SASL: &SASLConfig{Login: "acct"},
	}); err != nil {
		t.Fatalf("auto-EXTERNAL over TLS rejected: %v", err)
	}
}

// selfSignedCert generates a throwaway server certificate for 127.0.0.1
// and a pool trusting it.
func selfSignedCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), crand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "ircthing test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(crand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, pool
}

func TestManagerCTCPAutoReply(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))
	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)

	s.send(":pal!u@h PRIVMSG AlteredParadox :\x01VERSION\x01")
	if got := s.readCmd("NOTICE"); got.Param(0) != "pal" || !strings.Contains(got.Trailing(), "VERSION ircthing") {
		t.Fatalf("CTCP reply = %q", got.String())
	}

	// Channel-wide CTCP is ignored; the next NOTICE must answer the
	// direct PING, not the channel VERSION.
	s.send(":pal!u@h PRIVMSG #go :\x01VERSION\x01")
	s.send(":pal!u@h PRIVMSG AlteredParadox :\x01PING xyz\x01")
	if got := s.readCmd("NOTICE"); !strings.Contains(got.Trailing(), "PING xyz") {
		t.Fatalf("reply = %q, want the PING answer (channel CTCP ignored)", got.String())
	}
}

func TestManagerWHOXOnJoin(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))
	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)

	// Without WHOX in ISUPPORT: no query after NAMES. The next command we
	// read must be the WHO that follows once WHOX IS advertised.
	s.send(":AlteredParadox!u@h JOIN #go")
	s.send(":srv 353 AlteredParadox = #go :alice AlteredParadox")
	s.send(":srv 366 AlteredParadox #go :End of /NAMES list")

	// MONITOR is advertised too: the tail of this test uses MonitorAdd as a
	// wire fence, and live adds now no-op on servers without the token.
	s.send(":srv 005 AlteredParadox WHOX MONITOR :are supported by this server")
	s.send(":AlteredParadox!u@h JOIN #rust")
	s.send(":srv 353 AlteredParadox = #rust :bob AlteredParadox")
	s.send(":srv 366 AlteredParadox #rust :End of /NAMES list")
	who := s.readCmd("WHO")
	if who.Param(0) != "#rust" || who.Param(1) != "%tnfa,"+whoxToken {
		t.Fatalf("WHO = %q, want #rust %%tnfa,%s", who.String(), whoxToken)
	}

	// A NAMES refresh does not re-query; the 354 replies land in the
	// roster (away + account).
	s.send(":srv 354 AlteredParadox " + whoxToken + " bob G bobacct")
	s.send(":srv 366 AlteredParadox #rust :End of /NAMES list")
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, ms, ok := m.Channel("#rust")
		if ok && len(ms) == 2 && ms[1].Nick == "bob" && ms[1].Away && ms[1].Account == "bobacct" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("354 never applied: %v", ms)
		}
		time.Sleep(2 * time.Millisecond)
	}
	// Prove no second WHO was sent for either channel: solicit MONITOR
	// output and assert nothing WHO-shaped precedes it on the wire.
	if err := m.ReconcileMonitored([]string{"x"}); err != nil {
		t.Fatal(err)
	}
	for {
		got := s.read()
		if got.Command == "MONITOR" {
			break
		}
		if got.Command == "WHO" {
			t.Fatalf("unexpected extra WHO before MONITOR: %q", got.String())
		}
	}
}

func TestManagerUTF8Only(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))
	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)

	// Latin-1 é: invalid as UTF-8. Without UTF8ONLY it passes through
	// untouched (IRC is bytes, historically).
	if err := m.Send(newMsg("PRIVMSG", "#go", "caf\xe9 one")); err != nil {
		t.Fatal(err)
	}
	if got := s.readCmd("PRIVMSG"); got.Trailing() != "caf\xe9 one" {
		t.Fatalf("pre-UTF8ONLY trailing = %q", got.Trailing())
	}

	// Once the server advertises UTF8ONLY, invalid sequences are
	// replaced (the spec forbids sending non-UTF-8 at all).
	s.send(":srv 005 AlteredParadox UTF8ONLY :are supported by this server")
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := m.isup.Raw("UTF8ONLY"); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("005 UTF8ONLY never applied")
		}
		time.Sleep(2 * time.Millisecond)
	}
	if err := m.Send(newMsg("PRIVMSG", "#go", "caf\xe9 two")); err != nil {
		t.Fatal(err)
	}
	if got := s.readCmd("PRIVMSG"); got.Trailing() != "caf\uFFFD two" {
		t.Fatalf("post-UTF8ONLY trailing = %q, want caf\uFFFD two", got.Trailing())
	}
}

func TestManagerQuitNickAffected(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))
	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)

	s.send(":AlteredParadox!u@h JOIN #a")
	s.send(":srv 353 AlteredParadox = #a :alice AlteredParadox")
	s.send(":srv 366 AlteredParadox #a :x")
	s.send(":AlteredParadox!u@h JOIN #b")
	s.send(":srv 353 AlteredParadox = #b :alice bob AlteredParadox")
	s.send(":srv 366 AlteredParadox #b :x")
	s.send(":alice!u@h QUIT :gone fishing")

	deadline := time.Now().Add(5 * time.Second)
	for {
		select {
		case ev := <-m.Events():
			if ev.Kind == EventMessage && ev.Msg.Command == "QUIT" {
				if len(ev.Affected) != 2 || ev.Affected[0] != "#a" || ev.Affected[1] != "#b" {
					t.Fatalf("QUIT Affected = %v, want [#a #b]", ev.Affected)
				}
				// The roster processed it after the capture.
				if _, ms, _ := m.Channel("#b"); len(ms) != 2 {
					t.Fatalf("#b members after quit = %v", ms)
				}
				return
			}
			if ev.Kind == EventMessage && ev.Msg.Command != "QUIT" && len(ev.Affected) != 0 {
				t.Fatalf("%s carries Affected %v", ev.Msg.Command, ev.Affected)
			}
		case <-time.After(time.Until(deadline)):
			t.Fatal("QUIT event never arrived")
		}
	}
}

// The writer boundary drops any message carrying framing bytes, even a
// handshake line built from a tainted config that slipped past
// validation — the connection is torn down and the injected line never
// reaches the wire.
func TestWriterRejectsFramingInHandshake(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)

	cfg := testCfg(ln.Addr().String())
	m, err := NewManager(cfg)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	// Taint AFTER construction: validateRegistrationLines now rejects a
	// framing-tainted registration line up front, so inject past it to
	// exercise the writer's FATAL framing guard as the defense-in-depth
	// backstop for a line that reaches the writer some other way.
	m.cfg.Realname = "evil\r\nOPER admin secret" // injected extra command
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Run did not return after cancel")
		}
	})

	s := accept(t, conns)
	// CAP LS and NICK precede USER and are clean; the USER line is the
	// tainted one, so the connection dies at or before it. The server
	// must never see an OPER line. Read until the connection closes or a
	// short window elapses, asserting no injected command appears.
	s.c.SetReadDeadline(time.Now().Add(2 * time.Second))
	r := ircv4.NewReader(s.c)
	for {
		msg, err := r.ReadMessage()
		if err != nil {
			break // connection torn down (expected) or deadline
		}
		if msg.Command == "OPER" {
			t.Fatalf("injected OPER reached the wire: %q", msg.String())
		}
		if msg.Command == "USER" {
			t.Fatalf("tainted USER line was written: %q", msg.String())
		}
	}
}

// Distinct channels that rfc1459 would merge but ascii keeps separate
// are both joined: the configured list must not be folded before the
// server's CASEMAPPING is known.
func TestManagerAutojoinPreservesDistinctChannels(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	cfg := testCfg(ln.Addr().String())
	cfg.Channels = []string{"#[x]", "#{x}"} // rfc1459-equal, ascii-distinct
	m := startManager(t, cfg)

	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)

	got := map[string]bool{}
	got[s.readCmd("JOIN").Param(0)] = true
	got[s.readCmd("JOIN").Param(0)] = true
	if !got["#[x]"] || !got["#{x}"] {
		t.Fatalf("joined = %v, want both #[x] and #{x}", got)
	}
}

// A user message sent immediately after registration never overtakes
// the autojoin JOIN on the wire: rejoins are queued (to the priority
// internal path) before the connection is exposed as send-ready.
func TestManagerJoinPrecedesUserMessage(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	cfg := testCfg(ln.Addr().String())
	cfg.Channels = []string{"#go"}
	m := startManager(t, cfg)

	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)

	// Queue a user PRIVMSG the instant we are send-ready.
	for {
		if err := m.Send(newMsg("PRIVMSG", "#go", "hi")); err == nil {
			break
		}
		time.Sleep(time.Millisecond)
	}

	// The JOIN must reach the server before the PRIVMSG.
	sawJoin := false
	for i := 0; i < 10; i++ {
		msg := s.read()
		switch msg.Command {
		case "JOIN":
			sawJoin = true
		case "PRIVMSG":
			if !sawJoin {
				t.Fatal("PRIVMSG reached the server before its JOIN")
			}
			return
		}
	}
	t.Fatal("never saw the PRIVMSG")
}

// The read loop must service server traffic concurrently with a throttled
// many-channel rejoin, not block behind it: queueing all JOINs inline
// before reading froze input for minutes at the 50-channel load this
// bouncer targets (missing PINGs, stalling every buffer). Here a slow
// writer + 40 channels means an inline rejoin would take ~0.5s+; the live
// PRIVMSG must still be serviced promptly.
func TestReadLoopNotBlockedDuringRejoin(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	cfg := testCfg(ln.Addr().String())
	cfg.SendBurst = 1 // no burst: JOINs pace one at a time
	cfg.SendInterval = 25 * time.Millisecond
	chans := make([]string, 40)
	for i := range chans {
		chans[i] = "#c" + strconv.Itoa(i)
	}
	cfg.Channels = chans
	m := startManager(t, cfg)

	s := accept(t, conns)
	s.register("AlteredParadox")
	// Live traffic arrives while the JOINs are still trickling out.
	s.send(":bob!u@h PRIVMSG #c0 :live")

	got := make(chan struct{})
	go func() {
		for ev := range m.Events() {
			if ev.Kind == EventMessage && ev.Msg.Command == "PRIVMSG" && ev.Msg.Trailing() == "live" {
				close(got)
				return
			}
		}
	}()
	select {
	case <-got:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("read loop blocked behind the throttled rejoin: live PRIVMSG not serviced")
	}
}

// A server streaming an oversized incoming multiline batch is
// disconnected rather than allowed to grow memory without bound.
func TestManagerDisconnectsOversizedBatch(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))

	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)

	s.send(":srv BATCH +b draft/multiline #go")
	line := "@batch=b;draft/multiline-concat :a!u@h PRIVMSG #go :" + strings.Repeat("z", 500)
	for i := 0; i < maxMLBatchBytes/500+4; i++ {
		// The manager drops the connection as soon as the batch crosses
		// the cap — while this loop is still writing. A write error here
		// is that disconnect arriving early (broken pipe / reset), which
		// is the behaviour under test, not a failure; the reconnect
		// below is the assertion.
		if err := s.trySend(line); err != nil {
			break
		}
	}

	// The manager tears the connection down and reconnects (testCfg
	// backoff is short), so a second connection arrives.
	s2 := accept(t, conns)
	s2.register("AlteredParadox")
	waitState(t, m, StateRegistered)
}

func TestSummarizeIRCLineIsContentFree(t *testing.T) {
	for _, in := range []string{
		"PASS hunter2",
		"AUTHENTICATE AGF0YgBwYXNzd29yZA==",
		"@account=alice :bob!user@secret.example PRIVMSG #private :hello world",
		"NOTICE bob :signed-url=https://example.test/?token=secret",
	} {
		got := summarizeIRCLine(in)
		for _, secret := range []string{"hunter2", "AGF0YgBwYXNzd29yZA==", "alice", "bob", "secret", "private", "hello", "signed-url", "example.test"} {
			if strings.Contains(got, secret) {
				t.Fatalf("summarizeIRCLine(%q) leaked %q: %q", in, secret, got)
			}
		}
		if !strings.Contains(got, "command=") || !strings.Contains(got, "bytes=") {
			t.Fatalf("summarizeIRCLine(%q) lacks diagnostic fields: %q", in, got)
		}
	}
	if got := summarizeIRCLine("not a valid :irc line\r\n"); strings.Contains(got, "valid") || !strings.Contains(got, "bytes=") {
		t.Fatalf("malformed summary leaked content or lacks length: %q", got)
	}
}

func TestDebugEnvFlagRequiresExplicitTrue(t *testing.T) {
	for _, v := range []string{"1", "true", "TRUE", " yes ", "on"} {
		if !debugEnvFlag(v) {
			t.Errorf("debugEnvFlag(%q) = false, want true", v)
		}
	}
	for _, v := range []string{"", "0", "false", "off", "debug", "2"} {
		if debugEnvFlag(v) {
			t.Errorf("debugEnvFlag(%q) = true, want false", v)
		}
	}
}

func TestConfigRejectsOversizedRegistration(t *testing.T) {
	long := strings.Repeat("z", 600)
	base := func() Config { return Config{Addr: "x:1", Nick: "n", AllowPlaintext: true} }
	cases := []struct {
		name string
		mut  func(*Config)
	}{
		{"realname", func(c *Config) { c.Realname = long }},
		{"username", func(c *Config) { c.Username = long }},
		{"pass", func(c *Config) { c.Pass = long }},
		{"nick", func(c *Config) { c.Nick = long }},
		{"channel", func(c *Config) { c.Channels = []string{"#" + long} }},
	}
	for _, tc := range cases {
		cfg := base()
		tc.mut(&cfg)
		if _, err := NewManager(cfg); err == nil || !strings.Contains(err.Error(), "too long") {
			t.Fatalf("%s: err = %v, want registration-too-long", tc.name, err)
		}
	}
	if _, err := NewManager(base()); err != nil {
		t.Fatalf("normal config rejected: %v", err)
	}
}

// A hostile server that PINGs an over-long, non-compliant token must not
// tear our connection down: we answer with a PONG bounded to the line
// limit instead of building an over-length line the writer would fatally
// reject (which looped the connection — a remote reconnect-loop DoS). The
// connection stays up and keeps answering pings.
func TestOversizedPingAnsweredWithBoundedPong(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))

	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)

	s.send("PING :" + strings.Repeat("x", 600))
	pong := s.readCmd("PONG")
	if n := len(pong.Param(0)); n >= 600 || n > defaultLineLen {
		t.Fatalf("PONG token = %d bytes, want truncated to fit the line limit", n)
	}
	// The connection survived: a normal ping still round-trips (no teardown,
	// so no second accept()).
	s.send("PING :ok")
	if p := s.readCmd("PONG"); p.Param(0) != "ok" {
		t.Fatalf("PONG = %q, want ok", p.Param(0))
	}
}

// boundedPong echoes the server's PING token on the internal priority lane,
// which bypasses sendAll and hits the writer's FATAL checkFraming. A token
// carrying NUL or an embedded CR (irc.v4 trims only the trailing CRLF) must
// be stripped so it can never tear the connection down.
func TestBoundedPongStripsFraming(t *testing.T) {
	cases := []struct{ token, want string }{
		{"x\x00y", "xy"},
		{"a\rb\nc", "abc"},
		{"clean-token", "clean-token"},
	}
	for _, tc := range cases {
		out := boundedPong(&ircv4.Message{Command: "PING", Params: []string{tc.token}}, defaultLineLen)
		if got := out.Param(0); got != tc.want {
			t.Fatalf("boundedPong(%q) token = %q, want %q", tc.token, got, tc.want)
		}
		if err := checkFraming(out); err != nil {
			t.Fatalf("boundedPong(%q) produced a framing-unsafe PONG: %v", tc.token, err)
		}
	}
}

// Under UTF8ONLY the writer scrubs invalid bytes to U+FFFD (3 bytes) before
// its length check, so a PONG token near the line limit would inflate past
// it and fatally tear the connection down. boundedPong's tighter budget
// keeps the scrubbed PONG within LINELEN; the connection survives.
func TestPongSurvivesUTF8ScrubInflation(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))

	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)

	// Advertise UTF8ONLY so scrubUTF8 activates; wait until applied.
	s.send(":irc.test 005 AlteredParadox UTF8ONLY :are supported by this server")
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, ok := m.isup.Raw("UTF8ONLY"); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("UTF8ONLY never applied")
		}
		time.Sleep(2 * time.Millisecond)
	}

	// A PING whose token is invalid bytes interleaved with valid ones, so
	// scrubbing roughly doubles its length.
	s.send("PING :" + strings.Repeat("a\xff", 250))
	pong := s.readCmd("PONG") // sent, not a teardown
	if len(pong.Param(0)) == 0 {
		t.Fatal("empty PONG")
	}
	// Still up: a normal ping round-trips.
	s.send("PING :ok")
	if p := s.readCmd("PONG"); p.Param(0) != "ok" {
		t.Fatalf("PONG = %q, want ok (connection survived)", p.Param(0))
	}
}

// A hostile 366 (end-of-NAMES) with an over-length channel name would build
// an over-length auto-WHOX that the writer rejects fatally, looping the
// connection. maybeWHOX drops the doomed WHO instead; the connection lives.
func TestOversizedWhoxChannelDoesNotTearDown(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))

	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)

	// Advertise WHOX so the auto-WHOX path is active; wait until applied.
	s.send(":irc.test 005 AlteredParadox WHOX :are supported by this server")
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, ok := m.isup.Raw("WHOX"); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("WHOX never applied")
		}
		time.Sleep(2 * time.Millisecond)
	}

	// End-of-NAMES for an over-length channel name: the WHO must be dropped.
	s.send(":irc.test 366 AlteredParadox #" + strings.Repeat("A", 600) + " :End of NAMES")
	s.send("PING :ok")
	if p := s.readCmd("PONG"); p.Param(0) != "ok" {
		t.Fatalf("PONG = %q, want ok (oversized WHOX must not tear the connection down)", p.Param(0))
	}
}

// A CTCP query from a hostile, invalid-UTF-8 nick under UTF8ONLY: the reply
// NOTICE names that nick, and scrubbing inflates it past LINELEN. sendAll
// must reject the reply (which m.Send then drops) rather than let it reach
// the writer's fatal post-scrub length check and loop the connection.
func TestCTCPReplySurvivesUTF8ScrubInflation(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))

	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)

	s.send(":irc.test 005 AlteredParadox UTF8ONLY :are supported by this server")
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, ok := m.isup.Raw("UTF8ONLY"); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("UTF8ONLY never applied")
		}
		time.Sleep(2 * time.Millisecond)
	}

	// A nick of invalid bytes that fits unscrubbed but ~doubles once scrubbed.
	badNick := strings.Repeat("a\xff", 200)
	s.send(":" + badNick + "!u@h PRIVMSG AlteredParadox :\x01VERSION\x01")
	s.send("PING :ok")
	if p := s.readCmd("PONG"); p.Param(0) != "ok" {
		t.Fatalf("PONG = %q, want ok (oversized CTCP reply must not tear the connection down)", p.Param(0))
	}
}

// rejoinable must reject an invalid-UTF-8 channel whose scrubbed form
// overflows LINELEN under UTF8ONLY, so it is never stored in the rejoin set
// (which would fatally fail the writer on every reconnect and brick the
// network).
func TestRejoinableRejectsUTF8Inflation(t *testing.T) {
	m, err := NewManager(Config{Addr: "x:1", Nick: "AlteredParadox", AllowPlaintext: true})
	if err != nil {
		t.Fatal(err)
	}
	bad := "#" + strings.Repeat("a\xff", 200) // ~401 raw bytes, ~801 scrubbed
	// Without UTF8ONLY there is no inflation, so it fits and is rejoinable.
	if !m.rejoinable(bad, "") {
		t.Fatal("pre-UTF8ONLY: channel fits unscrubbed, want rejoinable")
	}
	// Under UTF8ONLY the scrubbed form overflows, so it must be rejected.
	m.isup.applyToken("UTF8ONLY", "")
	if m.rejoinable(bad, "") {
		t.Fatal("UTF8ONLY: invalid-UTF-8 channel must not be rejoinable")
	}
	if !m.rejoinable("#go", "") {
		t.Fatal("normal channel must remain rejoinable")
	}
}

// A server spoofing an unbounded stream of self-JOINs is torn down
// rather than growing the never-reset rejoin set without bound.
func TestManagerBoundsJoinedSet(t *testing.T) {
	m, err := NewManager(Config{Addr: "x:1", Nick: "AlteredParadox", AllowPlaintext: true})
	if err != nil {
		t.Fatal(err)
	}
	m.nick.Store("AlteredParadox")
	var terr error
	for i := 0; i <= maxJoinedChannels+1; i++ {
		terr = m.trackJoinIntent(ircv4.MustParseMessage(":AlteredParadox!u@h JOIN #c" + strconv.Itoa(i)))
		if terr != nil {
			break
		}
	}
	if terr == nil {
		t.Fatal("no error after exceeding the joined-channel cap")
	}
	if len(m.joined) > maxJoinedChannels {
		t.Fatalf("joined = %d, want <= %d", len(m.joined), maxJoinedChannels)
	}
}

// A combined self-PART (comma-list) clears every listed channel from the
// rejoin set — not just the literal comma-joined string.
func TestTrackJoinIntentMultiPart(t *testing.T) {
	m, err := NewManager(Config{Addr: "x:1", Nick: "AlteredParadox", AllowPlaintext: true})
	if err != nil {
		t.Fatal(err)
	}
	m.nick.Store("AlteredParadox")
	for _, ch := range []string{"#a", "#b", "#c"} {
		if err := m.trackJoinIntent(ircv4.MustParseMessage(":AlteredParadox!u@h JOIN " + ch)); err != nil {
			t.Fatal(err)
		}
	}
	if len(m.joined) != 3 {
		t.Fatalf("joined = %d, want 3", len(m.joined))
	}
	if err := m.trackJoinIntent(ircv4.MustParseMessage(":AlteredParadox!u@h PART #a,#c :bye")); err != nil {
		t.Fatal(err)
	}
	if len(m.joined) != 1 {
		t.Fatalf("joined = %d after multi-PART, want 1", len(m.joined))
	}
	if _, ok := m.joined["#b"]; !ok {
		t.Fatalf("joined = %v after multi-PART, want just #b", m.joined)
	}
}

// A spoofed self-JOIN with a framing or over-length channel name is not
// stored as rejoin intent, so it cannot brick the network on reconnect.
func TestTrackJoinRejectsPoisonedChannel(t *testing.T) {
	m, err := NewManager(Config{Addr: "x:1", Nick: "AlteredParadox", AllowPlaintext: true})
	if err != nil {
		t.Fatal(err)
	}
	m.nick.Store("AlteredParadox")

	bad := []string{
		"#" + strings.Repeat("A", 600), // over the 512 line limit at rejoin
		"#chan\r\nOPER a b",            // framing injection
		"#nul\x00byte",                 // NUL
		"notachannel",                  // not a channel name
	}
	for _, ch := range bad {
		if err := m.trackJoinIntent(ircv4.MustParseMessage(":AlteredParadox!u@h JOIN " + ch)); err != nil {
			t.Fatalf("trackJoinIntent(%q) errored: %v", ch, err)
		}
	}
	if len(m.joined) != 0 {
		t.Fatalf("poisoned channels stored: %v", m.joined)
	}
	// A normal channel is still tracked.
	if err := m.trackJoinIntent(ircv4.MustParseMessage(":AlteredParadox!u@h JOIN #good")); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.joined["#good"]; !ok {
		t.Fatalf("valid channel not tracked: %v", m.joined)
	}
}

func TestISupportKeyCap(t *testing.T) {
	s := newISupport()
	for i := 0; i < maxISupportKeys+100; i++ {
		s.handle(ircv4.MustParseMessage(":srv 005 me K" + strconv.Itoa(i) + "=x :are supported"))
	}
	s.mu.Lock()
	n := len(s.raw)
	s.mu.Unlock()
	if n > maxISupportKeys {
		t.Fatalf("ISUPPORT raw map = %d keys, want <= %d", n, maxISupportKeys)
	}
}

func TestCapListCap(t *testing.T) {
	dst := map[string]string{}
	var fields []string
	for i := 0; i < maxAdvertisedCaps+100; i++ {
		fields = append(fields, "cap"+strconv.Itoa(i))
	}
	parseCapList(strings.Join(fields, " "), dst)
	if len(dst) > maxAdvertisedCaps {
		t.Fatalf("cap map = %d, want <= %d", len(dst), maxAdvertisedCaps)
	}
}

// A hostile server that ends NAMES for endlessly varying channels must not
// grow the per-connection whoxDone set without bound.
func TestWHOXDoneCap(t *testing.T) {
	m, err := NewManager(Config{Addr: "x:1", Nick: "AlteredParadox", AllowPlaintext: true})
	if err != nil {
		t.Fatal(err)
	}
	m.isup.handle(ircv4.MustParseMessage(":srv 005 AlteredParadox WHOX :are supported"))
	for i := 0; i < maxJoinedChannels+100; i++ {
		m.maybeWHOX("#c" + strconv.Itoa(i))
	}
	if len(m.whoxDone) > maxJoinedChannels {
		t.Fatalf("whoxDone = %d keys, want <= %d", len(m.whoxDone), maxJoinedChannels)
	}
}

// Under no-implicit-names, a fresh self-JOIN must re-arm EnsureNames so
// the roster reloads after a part/rejoin (or channel forward/cycle).
func TestEnsureNamesReArmedOnRejoin(t *testing.T) {
	m, err := NewManager(Config{Addr: "x:1", Nick: "AlteredParadox", AllowPlaintext: true})
	if err != nil {
		t.Fatal(err)
	}
	m.nick.Store("AlteredParadox")
	m.registered.Store(true)
	m.setCaps(map[string]bool{"no-implicit-names": true})

	drainNames := func() int {
		n := 0
		for {
			select {
			case msg := <-m.out:
				if msg.Command == "NAMES" {
					n++
				}
			default:
				return n
			}
		}
	}

	m.EnsureNames("#c")
	if drainNames() != 1 {
		t.Fatal("first EnsureNames did not send NAMES")
	}
	m.EnsureNames("#c") // already requested -> no send
	if drainNames() != 0 {
		t.Fatal("EnsureNames re-sent NAMES without a rejoin")
	}
	// A self-JOIN (part/rejoin cycle) re-arms it.
	if err := m.trackJoinIntent(ircv4.MustParseMessage(":AlteredParadox!u@h JOIN #c")); err != nil {
		t.Fatal(err)
	}
	m.EnsureNames("#c")
	if drainNames() != 1 {
		t.Fatal("EnsureNames did not re-fetch NAMES after a rejoin")
	}
}

// A dropped NAMES (full send queue) is retried on the next view rather
// than leaving the roster permanently empty.
func TestEnsureNamesRetriesOnDroppedSend(t *testing.T) {
	m, err := NewManager(Config{Addr: "x:1", Nick: "AlteredParadox", AllowPlaintext: true})
	if err != nil {
		t.Fatal(err)
	}
	m.registered.Store(true)
	m.setCaps(map[string]bool{"no-implicit-names": true})

	// Fill the send queue so the NAMES send is dropped.
	for len(m.out) < cap(m.out) {
		m.out <- newMsg("PING", "x")
	}
	m.EnsureNames("#c") // dropped; must NOT mark requested
	// Drain and retry with room available.
	for len(m.out) > 0 {
		<-m.out
	}
	m.EnsureNames("#c")
	got := 0
	for len(m.out) > 0 {
		if (<-m.out).Command == "NAMES" {
			got++
		}
	}
	if got != 1 {
		t.Fatalf("NAMES sends after retry = %d, want 1 (dropped request retried)", got)
	}
}

// A server that registers us and then drops the link (a post-welcome
// K-line, excess flood during the rejoin burst, a bouncer evicting us)
// must not pin the client in a minimum-delay reconnect loop: the backoff
// ladder resets only after the connection stayed registered for
// Backoff.Stable, not the instant 001 arrives.
func TestBackoffGrowsWhenRegistrationDoesNotStick(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	cfg := testCfg(ln.Addr().String())
	cfg.Backoff = BackoffConfig{Min: 50 * time.Millisecond, Max: 2 * time.Second}
	startManager(t, cfg)

	// Six register-then-drop cycles. The delay before attempt n is uniform
	// in [Min<<n/2, Min<<n): 25-50ms, 50-100ms, 100-200ms, 200-400ms,
	// 400-800ms — while a backoff reset on every 001 keeps each at 25-50ms.
	var accepted []time.Time
	for i := 0; i < 6; i++ {
		s := accept(t, conns)
		accepted = append(accepted, time.Now())
		s.register("AlteredParadox")
		s.c.Close()
	}
	// The 5th gap includes the 5th delay (attempt 4 -> >= 400ms).
	if gap := accepted[5].Sub(accepted[4]); gap < 200*time.Millisecond {
		t.Fatalf("reconnect delay after five register-then-drop cycles = %v, want >= 200ms (backoff reset on 001?)", gap)
	}
}

// A connection that stays registered past Backoff.Stable does reset the
// ladder, so the next drop reconnects from the minimum delay.
func TestBackoffResetsAfterStableUptime(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	cfg := testCfg(ln.Addr().String())
	cfg.Backoff = BackoffConfig{Min: 50 * time.Millisecond, Max: 2 * time.Second, Stable: 20 * time.Millisecond}
	m := startManager(t, cfg)

	// Four short-lived registrations climb the ladder.
	for i := 0; i < 4; i++ {
		s := accept(t, conns)
		s.register("AlteredParadox")
		s.c.Close()
	}
	// One that outlives Stable resets it.
	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)
	time.Sleep(3 * cfg.Backoff.Stable)
	s.c.Close()
	dropped := time.Now()
	accept(t, conns)
	// Attempt 0 again: 25-50ms, not the 200-400ms of attempt 3 (or the
	// 400-800ms of attempt 4). Loose upper bound for a loaded box.
	if gap := time.Since(dropped); gap >= 150*time.Millisecond {
		t.Fatalf("reconnect delay after a stable connection = %v, want < 150ms (ladder not reset)", gap)
	}
}

// A PRIVMSG/NOTICE is relayed with our ":nick!user@host " prefix in front,
// and RFC 2812 §2.3's 512-byte limit bounds THAT line for the recipients:
// a line that fits our socket but not theirs is silently truncated for
// everyone. sendAll must budget the prefix — from the actual mask once a
// self-prefixed line / 396 / CHGHOST revealed it, else a conservative
// fallback — and forget it on reconnect.
func TestSendBudgetsRelayPrefix(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))

	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)

	// text(n) yields a PRIVMSG whose bare wire line (+CRLF) is n bytes.
	text := func(n int) *ircv4.Message {
		msg := newMsg("PRIVMSG", "#go", "x")
		msg.Params[1] = strings.Repeat("x", n-len(msg.String())+1-2)
		if got := len(msg.String()) + 2; got != n {
			t.Fatalf("text(%d) built a %d-byte line", n, got)
		}
		return msg
	}
	waitPrefix := func(want int) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for m.ownPrefixLen() != want {
			if time.Now().After(deadline) {
				t.Fatalf("ownPrefixLen = %d, want %d", m.ownPrefixLen(), want)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}

	// Unknown mask: ":AlteredParadox!" + 10 + "@" + 63 + " " = 91 bytes,
	// so 421 is the budget.
	waitPrefix(1 + 14 + 1 + fallbackUserLen + 1 + fallbackHostLen + 1)
	if err := m.Send(text(500)); err == nil {
		t.Fatal("500-byte PRIVMSG accepted with an unknown 91-byte prefix budget")
	} else if !strings.Contains(err.Error(), "prefix") {
		t.Fatalf("rejection should name the relayed prefix: %v", err)
	}
	if err := m.Send(text(421)); err != nil {
		t.Fatalf("421-byte PRIVMSG rejected under the fallback budget: %v", err)
	}
	if err := m.Send(newMsg("WHOIS", strings.Repeat("n", 500))); err != nil {
		t.Fatalf("non-relayed 509-byte command rejected: %v", err)
	}

	// ISUPPORT USERLEN/HOSTLEN refine the fallback: 1+14+1+8+1+20+1 = 46.
	s.send(":irc.test 005 AlteredParadox USERLEN=8 HOSTLEN=20 :are supported")
	waitPrefix(46)
	if err := m.Send(text(466)); err != nil {
		t.Fatalf("466-byte PRIVMSG rejected under USERLEN/HOSTLEN budget: %v", err)
	}
	if err := m.Send(text(467)); err == nil {
		t.Fatal("467-byte PRIVMSG accepted under a 46-byte prefix budget")
	}

	// The JOIN echo reveals the real mask: ":AlteredParadox!~ap@example.org " = 32.
	s.send(":AlteredParadox!~ap@example.org JOIN #go")
	waitPrefix(32)
	if err := m.Send(text(480)); err != nil {
		t.Fatalf("480-byte PRIVMSG rejected with a 32-byte prefix: %v", err)
	}
	if err := m.Send(text(481)); err == nil {
		t.Fatal("481-byte PRIVMSG accepted with a 32-byte prefix")
	}
	// The relayed check applies to NOTICE too.
	if err := m.Send(newMsg("NOTICE", "#go", strings.Repeat("x", 481-len("NOTICE #go ")-2))); err == nil {
		t.Fatal("481-byte NOTICE accepted with a 32-byte prefix")
	}

	// A cloak via 396 replaces the host (user kept): 1+14+1+3+1+37+1 = 58.
	s.send(":irc.test 396 AlteredParadox a-much-longer-cloak-name-for-the-test :is now your visible host")
	waitPrefix(58)
	if err := m.Send(text(480)); err == nil {
		t.Fatal("480-byte PRIVMSG accepted after a 396 grew the prefix to 58")
	}

	// CHGHOST replaces both: 1+14+1+2+1+8+1 = 28.
	s.send(":AlteredParadox!~ap@a-much-longer-cloak-name-for-the-test CHGHOST ap new.host")
	waitPrefix(28)
	if err := m.Send(text(484)); err != nil {
		t.Fatalf("484-byte PRIVMSG rejected after CHGHOST shrank the prefix to 28: %v", err)
	}

	// Multiline goes through the same budget (framing 45 + prefix 28).
	if err := m.SendMultiline("#go", []string{strings.Repeat("y", 439), "b"}, nil); err != nil {
		t.Fatalf("multiline within budget rejected: %v", err)
	}
	if err := m.SendMultiline("#go", []string{strings.Repeat("y", 440), "b"}, nil); err == nil {
		t.Fatal("multiline line over the relayed budget accepted")
	}

	// A reconnect forgets the mask: back to the fallback until re-learned.
	s.c.Close()
	waitState(t, m, StateDisconnected)
	s2 := accept(t, conns)
	s2.register("AlteredParadox")
	waitState(t, m, StateRegistered)
	waitPrefix(91)
}

// A +k channel must come back after a reconnect: the key of our own
// outgoing JOIN (the echo never carries it) rides on the rejoin JOIN, a
// configured key is sent from the first connect, an explicitly keyless
// JOIN clears it, and a PART forgets it. ChannelKey exposes the outgoing
// key to the hub so it can be persisted with the autojoin entry.
func TestManagerRejoinsWithChannelKey(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	cfg := testCfg(ln.Addr().String())
	cfg.Channels = []string{"#cfg", "#open"}
	cfg.ChannelKeys = map[string]string{"#cfg": "cfgkey"}
	m := startManager(t, cfg)

	expectJoins := func(s *srvConn, want ...string) {
		t.Helper()
		for _, w := range want {
			if got := s.readCmd("JOIN").String(); got != w {
				t.Fatalf("rejoin = %q, want %q", got, w)
			}
		}
	}
	waitKey := func(ch, want string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for m.ChannelKey(ch) != want {
			if time.Now().After(deadline) {
				t.Fatalf("ChannelKey(%q) = %q, want %q", ch, m.ChannelKey(ch), want)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}

	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)
	expectJoins(s, "JOIN #cfg cfgkey", "JOIN #open")

	// The user joins a keyed channel; the server echoes it without the key.
	if err := m.Send(newMsg("JOIN", "#Dyn", "dynkey")); err != nil {
		t.Fatal(err)
	}
	s.readCmd("JOIN")
	s.send(":AlteredParadox!u@h JOIN #dyn")
	waitKey("#DYN", "dynkey") // folded lookup, for the hub's persist path

	s.c.Close()
	waitState(t, m, StateDisconnected)
	s2 := accept(t, conns)
	s2.register("AlteredParadox")
	expectJoins(s2, "JOIN #cfg cfgkey", "JOIN #dyn dynkey", "JOIN #open")
	// The rejoin echo does not disturb the stored keys (not an outgoing
	// key), and a new connection starts with no outgoing keys.
	s2.send(":AlteredParadox!u@h JOIN #cfg")
	s2.send(":AlteredParadox!u@h JOIN #dyn")
	if got := m.ChannelKey("#dyn"); got != "" {
		t.Fatalf("ChannelKey after reconnect = %q, want empty", got)
	}

	// An explicitly keyless JOIN clears the key; a PART forgets the channel.
	if err := m.Send(newMsg("JOIN", "#dyn")); err != nil {
		t.Fatal(err)
	}
	s2.readCmd("JOIN")
	s2.send(":AlteredParadox!u@h JOIN #dyn")
	if err := m.Send(newMsg("JOIN", "#cfg", "newkey")); err != nil {
		t.Fatal(err)
	}
	s2.readCmd("JOIN")
	s2.send(":AlteredParadox!u@h JOIN #cfg")
	waitKey("#cfg", "newkey")
	s2.send(":AlteredParadox!u@h JOIN #open")
	s2.send(":AlteredParadox!u@h PART #open")
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, _, ok := m.Channel("#open"); !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("PART never processed")
		}
		time.Sleep(2 * time.Millisecond)
	}

	s2.c.Close()
	waitState(t, m, StateDisconnected)
	s3 := accept(t, conns)
	s3.register("AlteredParadox")
	expectJoins(s3, "JOIN #cfg newkey", "JOIN #dyn")
	s3.c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if msg, err := s3.r.ReadMessage(); err == nil && msg.Command == "JOIN" {
		t.Fatalf("unexpected extra join: %s", msg.String())
	}
}

// noteJoinKeys follows RFC 2812 §3.2.1's parallel lists (key i for channel
// i), ignores non-channels and unusable keys, and a self-JOIN echo the
// user did not send (a forward, the rejoin) keeps the configured key.
func TestJoinKeyBookkeeping(t *testing.T) {
	m, err := NewManager(Config{Addr: "x:1", Nick: "AlteredParadox", AllowPlaintext: true,
		Channels: []string{"#Cfg"}, ChannelKeys: map[string]string{"#Cfg": "cfgkey"}})
	if err != nil {
		t.Fatal(err)
	}
	m.nick.Store("AlteredParadox")
	m.noteJoinKeys(newMsg("JOIN", "#a,#b,#c,0,#d", "k1,k2,,bad key"))
	for ch, want := range map[string]string{"#a": "k1", "#b": "k2", "#c": "", "#d": "", "0": "", "#A": "k1"} {
		if got := m.ChannelKey(ch); got != want {
			t.Fatalf("ChannelKey(%q) = %q, want %q", ch, got, want)
		}
	}
	m.noteJoinKeys(newMsg("JOIN", "#long", strings.Repeat("k", maxJoinKeyBytes+1)))
	if got := m.ChannelKey("#long"); got != "" {
		t.Fatalf("over-long key recorded: %q", got)
	}

	// Echoes stamp the outgoing keys into the rejoin set; a JOIN with no
	// outgoing record (the forward to #cfg) keeps the seeded key — on every
	// fold-equal spelling when the key is explicit.
	for _, ch := range []string{"#a", "#c", "#cfg"} {
		if err := m.trackJoinIntent(ircv4.MustParseMessage(":AlteredParadox!u@h JOIN " + ch)); err != nil {
			t.Fatal(err)
		}
	}
	if m.joined["#a"] != "k1" || m.joined["#c"] != "" || m.joined["#cfg"] != "cfgkey" || m.joined["#Cfg"] != "cfgkey" {
		t.Fatalf("joined = %v", m.joined)
	}
	m.noteJoinKeys(newMsg("JOIN", "#CFG", "k3"))
	if err := m.trackJoinIntent(ircv4.MustParseMessage(":AlteredParadox!u@h JOIN #cfg")); err != nil {
		t.Fatal(err)
	}
	if m.joined["#cfg"] != "k3" || m.joined["#Cfg"] != "k3" {
		t.Fatalf("explicit key not applied to every spelling: %v", m.joined)
	}
	// PART forgets both the intent and the outgoing key.
	if err := m.trackJoinIntent(ircv4.MustParseMessage(":AlteredParadox!u@h PART #a,#CFG")); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.joined["#a"]; ok || m.ChannelKey("#a") != "" || m.ChannelKey("#cfg") != "" {
		t.Fatalf("PART left state behind: joined=%v key=%q", m.joined, m.ChannelKey("#a"))
	}
	if len(m.joined) != 1 || m.joined["#c"] != "" {
		t.Fatalf("joined after PART = %v, want just #c", m.joined)
	}
}

// A JOIN answered with "FAIL JOIN CHANNEL_RENAMED" (draft/channel-rename)
// takes the old name off the rejoin list. Left there, every reconnect would
// rejoin it and be redirected again — reopening the channel even after the
// user had left it under its new name.
func TestRedirectedJoinMovesIntentToTheNewName(t *testing.T) {
	m, err := NewManager(Config{Addr: "x:1", Nick: "AlteredParadox", AllowPlaintext: true, Channels: []string{"#old", "#keep"}})
	if err != nil {
		t.Fatal(err)
	}
	m.nick.Store("AlteredParadox")
	noSend := func([]*ircv4.Message) error { return nil }
	feed := func(line string) {
		t.Helper()
		if _, err := m.onLiveLine(ircv4.MustParseMessage(line), noSend); err != nil {
			t.Fatal(err)
		}
	}
	m.noteJoinKeys(ircv4.MustParseMessage("JOIN #old sesame")) // how the JOIN was attempted
	feed(":srv FAIL JOIN CHANNEL_RENAMED #OLD #new :The channel has been renamed")
	// The intent and the attempted key have moved to the new name already:
	// if the redirected JOIN is refused, a reconnect still asks for the name
	// that exists, and the hub's redirected JOIN can carry the key.
	if got := m.ChannelKey("#new"); got != "sesame" {
		t.Fatalf("key for #new after the redirect = %q, want the one #old was attempted with", got)
	}
	if m.ChannelKey("#old") != "" {
		t.Fatal("the old name still holds the key")
	}
	feed(":AlteredParadox!u@h JOIN #new") // the hub followed the redirect
	rejoin := func() string {
		var names []string
		for _, msg := range m.rejoinList() {
			names = append(names, msg.Param(0))
		}
		return strings.Join(names, " ")
	}
	if got := rejoin(); strings.Contains(got, "#old") || !strings.Contains(got, "#new") || !strings.Contains(got, "#keep") {
		t.Fatalf("rejoin list after the redirect = %q, want #new and #keep without #old", got)
	}
	// The user leaves the renamed channel: a reconnect must not bring it back.
	feed(":AlteredParadox!u@h PART #new")
	if got := rejoin(); strings.Contains(got, "#old") || strings.Contains(got, "#new") {
		t.Fatalf("rejoin list after leaving = %q, want neither name", got)
	}
	// Other failures touch nothing.
	feed(":srv FAIL JOIN SOMETHING_ELSE #keep #x :no")
	feed(":srv FAIL JOIN CHANNEL_RENAMED #keep")             // malformed
	feed(":srv FAIL JOIN CHANNEL_RENAMED #keep #elsewhere")  // four parameters: the hub would not follow it
	feed(":srv FAIL JOIN CHANNEL_RENAMED #keep nochan :bad") // not a channel name
	if got := rejoin(); !strings.Contains(got, "#keep") {
		t.Fatalf("rejoin list = %q, want #keep untouched", got)
	}
}

// A line that does not parse ends that connection, after registration or
// before it, and the client connects again.
func TestMalformedLineDropsTheConnection(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))

	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)
	s.send("@time=2026-01-01T00:00:00.000Z ")
	waitState(t, m, StateDisconnected)

	s2 := accept(t, conns)
	s2.readCmd("CAP")
	s2.send("@a ")
	waitState(t, m, StateDisconnected)

	s3 := accept(t, conns)
	s3.register("AlteredParadox")
	waitState(t, m, StateRegistered)
}
