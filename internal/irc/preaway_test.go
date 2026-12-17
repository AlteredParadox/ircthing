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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ircv4 "gopkg.in/irc.v4"
)

func wireOf(msgs []*ircv4.Message) string {
	var out []string
	for _, m := range msgs {
		out = append(out, m.String())
	}
	return strings.Join(out, " | ")
}

// Connecting with nobody attached: "AWAY *" goes out ahead of CAP END, which
// the server accepts before registration once draft/pre-away is negotiated —
// so we are never shown as present in between. Not when somebody is
// attached, not without the capability.
func TestPreAwayBeforeCapEnd(t *testing.T) {
	for _, tc := range []struct {
		name       string
		caps       string
		unattended bool
		want       bool
	}{
		{"unattended, cap offered", "draft/pre-away message-tags", true, true},
		{"attended, cap offered", "draft/pre-away message-tags", false, false},
		{"unattended, cap not offered", "message-tags", true, false},
	} {
		cfg := Config{Addr: "irc.test:6697", TLS: true, Nick: "AlteredParadox", Unattended: func() bool { return tc.unattended }}
		if err := cfg.validate(); err != nil {
			t.Fatal(err)
		}
		h := newHandshake(&cfg)
		h.secure = true
		h.start()
		if _, _, err := h.handle(ircv4.MustParseMessage(":srv CAP * LS :" + tc.caps)); err != nil {
			t.Fatalf("%s: LS: %v", tc.name, err)
		}
		out, _, err := h.handle(ircv4.MustParseMessage(":srv CAP * ACK :" + tc.caps))
		if err != nil {
			t.Fatalf("%s: ACK: %v", tc.name, err)
		}
		got := wireOf(out)
		if tc.want {
			if got != "AWAY * | CAP END" || !h.sentAway {
				t.Errorf("%s: sent %q (sentAway=%v), want AWAY * then CAP END", tc.name, got, h.sentAway)
			}
		} else if got != "CAP END" || h.sentAway {
			t.Errorf("%s: sent %q (sentAway=%v), want CAP END alone", tc.name, got, h.sentAway)
		}
	}
}

// After registration the status follows attendance: "AWAY *" when the last
// browser has gone, a bare "AWAY" when one returns — once each, only with
// the capability, and never over the user's own away message.
func TestSyncPresenceFollowsAttendance(t *testing.T) {
	var unattended atomic.Bool
	m, err := NewManager(Config{Addr: "irc.test:6697", TLS: true, Nick: "AlteredParadox", Unattended: unattended.Load})
	if err != nil {
		t.Fatal(err)
	}
	sent := func() string {
		var out []*ircv4.Message
		for len(m.out) > 0 {
			out = append(out, <-m.out)
		}
		return wireOf(out)
	}
	m.setRegistered(true)

	// Without the capability nothing is ever sent.
	unattended.Store(true)
	m.SyncPresence()
	if got := sent(); got != "" {
		t.Fatalf("without draft/pre-away: sent %q", got)
	}

	m.caps.Store(map[string]bool{"draft/pre-away": true})
	m.SyncPresence()
	m.SyncPresence() // already away: nothing more
	if got := sent(); got != "AWAY *" {
		t.Fatalf("last browser gone: sent %q, want one AWAY *", got)
	}
	unattended.Store(false)
	m.SyncPresence()
	m.SyncPresence()
	if got := sent(); got != "AWAY" {
		t.Fatalf("a browser is back: sent %q, want one bare AWAY", got)
	}

	// The user's own away message is theirs: leaving and returning changes
	// nothing while it stands.
	if err := m.Send(newMsg("AWAY", "gone fishing")); err != nil {
		t.Fatal(err)
	}
	sent()
	unattended.Store(true)
	m.SyncPresence()
	unattended.Store(false)
	m.SyncPresence()
	if got := sent(); got != "" {
		t.Fatalf("with a manual away message: sent %q, want nothing", got)
	}
	// They clear it; the status is ours to manage again.
	if err := m.Send(newMsg("AWAY")); err != nil {
		t.Fatal(err)
	}
	sent()
	unattended.Store(true)
	m.SyncPresence()
	if got := sent(); got != "AWAY *" {
		t.Fatalf("after the user cleared their away: sent %q, want AWAY *", got)
	}

	// Not while disconnected.
	m.setRegistered(false)
	unattended.Store(false)
	m.SyncPresence()
	if got := sent(); got != "" {
		t.Fatalf("while disconnected: sent %q", got)
	}
}

// draft/pre-away announced after registration (CAP NEW) while nobody is
// attached: the ACK is the first moment the status can be set, and nothing
// else would set it until attendance next changes.
func TestPreAwayEnabledAfterRegistrationReconciles(t *testing.T) {
	var unattended atomic.Bool
	unattended.Store(true)
	m, err := NewManager(Config{Addr: "irc.test:6697", TLS: true, Nick: "AlteredParadox", Unattended: unattended.Load})
	if err != nil {
		t.Fatal(err)
	}
	m.setRegistered(true)
	m.SyncPresence() // on registering: no capability, nothing to send
	if len(m.out) != 0 {
		t.Fatalf("sent %d commands without the capability", len(m.out))
	}
	parse := ircv4.MustParseMessage
	if out := m.handleCapNotify(parse(":srv CAP AlteredParadox NEW :draft/pre-away")); len(out) != 1 || out[0].Param(1) != "draft/pre-away" {
		t.Fatalf("CAP NEW: out = %v, want one CAP REQ :draft/pre-away", out)
	}
	if len(m.out) != 0 {
		t.Fatal("AWAY was sent before the capability was acknowledged")
	}
	m.handleCapNotify(parse(":srv CAP AlteredParadox ACK :draft/pre-away"))
	if len(m.out) != 1 {
		t.Fatalf("after the ACK: %d commands queued, want one AWAY *", len(m.out))
	}
	if got := wireOf([]*ircv4.Message{<-m.out}); got != "AWAY *" {
		t.Fatalf("after the ACK: sent %q, want AWAY *", got)
	}
	// An ACK of something else later does not repeat it.
	m.handleCapNotify(parse(":srv CAP AlteredParadox ACK :away-notify"))
	if len(m.out) != 0 {
		t.Fatalf("an unrelated ACK queued %d commands", len(m.out))
	}
}

// The server's answer to an AWAY we sent on our own is not shown; the answer
// to the user's own command is.
func TestAutoAwayRepliesAreNotShown(t *testing.T) {
	m, err := NewManager(Config{Addr: "irc.test:6697", TLS: true, Nick: "AlteredParadox"})
	if err != nil {
		t.Fatal(err)
	}
	nowAway := ircv4.MustParseMessage(":srv 306 AlteredParadox :You have been marked as being away")
	unaway := ircv4.MustParseMessage(":srv 305 AlteredParadox :You are no longer marked as being away")
	if m.autoAwayReply(nowAway) {
		t.Fatal("a 306 nobody was waiting for was swallowed")
	}
	m.noteAway(newMsg("AWAY", "*"), true)
	if !m.autoAwayReply(nowAway) {
		t.Fatal("the answer to our own AWAY * was not swallowed")
	}
	if m.autoAwayReply(unaway) {
		t.Fatal("one automatic AWAY swallowed two answers")
	}
	// The user's own command expects nothing to be hidden.
	m.noteAway(newMsg("AWAY", "lunch"), false)
	if m.autoAwayReply(nowAway) {
		t.Fatal("the answer to the user's own AWAY was swallowed")
	}
	// Other numerics are never touched.
	m.noteAway(newMsg("AWAY"), true)
	if m.autoAwayReply(ircv4.MustParseMessage(":srv 301 AlteredParadox bob :away")) {
		t.Fatal("a 301 was swallowed")
	}
	// A new connection starts clean.
	m.resetAway()
	if m.autoAwayReply(unaway) {
		t.Fatal("an expectation survived the reconnect")
	}
}

// Reconciliations run concurrently — the grace timer firing while a browser
// attaches — and against the user's own /away. Whatever the interleaving,
// the last word on the wire must match the final attendance, and a manual
// away message must never be followed by an automatic one.
func TestSyncPresenceIsSerialized(t *testing.T) {
	for round := 0; round < 200; round++ {
		var unattended atomic.Bool
		m, err := NewManager(Config{Addr: "irc.test:6697", TLS: true, Nick: "AlteredParadox", Unattended: unattended.Load})
		if err != nil {
			t.Fatal(err)
		}
		m.caps.Store(map[string]bool{"draft/pre-away": true})
		m.setRegistered(true)

		// The timer says "nobody here" just as a browser attaches.
		unattended.Store(true)
		done := make(chan struct{}, 2)
		go func() { m.SyncPresence(); done <- struct{}{} }()
		go func() { unattended.Store(false); m.SyncPresence(); done <- struct{}{} }()
		<-done
		<-done
		last := ""
		for len(m.out) > 0 {
			last = (<-m.out).String()
		}
		if last == "AWAY *" {
			t.Fatalf("round %d: the connection was left AWAY * with a browser attached", round)
		}

		// The user's own /away racing a reconciliation.
		unattended.Store(true)
		go func() { m.SyncPresence(); done <- struct{}{} }()
		go func() { _ = m.Send(newMsg("AWAY", "gone fishing")); done <- struct{}{} }()
		<-done
		<-done
		var sent []string
		for len(m.out) > 0 {
			sent = append(sent, (<-m.out).String())
		}
		if n := len(sent); n > 0 && sent[n-1] != "AWAY :gone fishing" {
			t.Fatalf("round %d: sent %v — the user's away message was overwritten", round, sent)
		}
	}
}

// SendSecret refuses at the enqueue when the connection is not encrypted —
// under the same lock as the registered check, so it is about the
// connection the command would actually go out on.
func TestSendSecretNeedsAnEncryptedConnection(t *testing.T) {
	m, err := NewManager(Config{Addr: "irc.test:6667", Nick: "AlteredParadox", AllowPlaintext: true})
	if err != nil {
		t.Fatal(err)
	}
	reg := newMsg("REGISTER", "*", "*", "s3cret")
	if _, err := m.SendSecret(reg); err != ErrNotConnected {
		t.Fatalf("while disconnected: %v", err)
	}
	m.setRegistered(true)
	if _, err := m.SendSecret(reg); err != ErrInsecure || len(m.out) != 0 {
		t.Fatalf("over plaintext: err=%v queued=%d, want ErrInsecure and nothing queued", err, len(m.out))
	}
	if err := m.Send(newMsg("PRIVMSG", "#go", "hi")); err != nil {
		t.Fatalf("an ordinary send over plaintext: %v", err)
	}
	<-m.out
	m.secure.Store(true)
	m.connGen.Store(7)
	// It reports the generation of the connection it queued on.
	if gen, err := m.SendSecret(reg); err != nil || len(m.out) != 1 || gen != 7 || m.ConnGeneration() != 7 {
		t.Fatalf("over TLS: gen=%d err=%v queued=%d", gen, err, len(m.out))
	}
}

// A reconciliation that finds the send queue full is not dropped: nothing
// else would call again once the queue drains. It is tried again shortly,
// and reads the situation afresh when it is.
func TestSyncPresenceRetriesWhenTheQueueIsFull(t *testing.T) {
	old := presenceRetry
	presenceRetry = 10 * time.Millisecond
	defer func() { presenceRetry = old }()
	var unattended atomic.Bool
	m, err := NewManager(Config{Addr: "irc.test:6697", TLS: true, Nick: "AlteredParadox", Unattended: unattended.Load})
	if err != nil {
		t.Fatal(err)
	}
	m.setRegistered(true)
	m.caps.Store(map[string]bool{"draft/pre-away": true})
	fill := func() {
		for len(m.out) < cap(m.out) {
			m.out <- newMsg("PRIVMSG", "#busy", "backlog")
		}
	}
	drain := func() (away []string) {
		for len(m.out) > 0 {
			if msg := <-m.out; msg.Command == "AWAY" {
				away = append(away, wireOf([]*ircv4.Message{msg}))
			}
		}
		return away
	}
	waitAway := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if got := drain(); len(got) > 0 {
				if len(got) != 1 || got[0] != want {
					t.Fatalf("queued %q, want one %q", got, want)
				}
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
		t.Fatalf("no %q was queued once the queue had room", want)
	}

	// The last browser leaves while the queue is full.
	fill()
	unattended.Store(true)
	m.SyncPresence()
	m.SyncPresence() // a second call does not stack a second retry
	if got := drain(); len(got) != 0 {
		t.Fatalf("queued %q into a full queue", got)
	}
	waitAway("AWAY *") // the queue has room now: the retry gets through

	// A retry reads attendance afresh: the browser is back before it runs,
	// and what is still wrong by then (we are marked away) is what is fixed.
	fill()
	unattended.Store(false)
	m.SyncPresence()
	drain()
	waitAway("AWAY")

	// Nothing left to do: no further retries keep running.
	time.Sleep(5 * presenceRetry)
	if got := drain(); len(got) != 0 {
		t.Fatalf("a retry queued %q with nothing to reconcile", got)
	}
}
