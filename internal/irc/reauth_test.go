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
	"encoding/base64"
	"testing"
	"time"

	ircv4 "gopkg.in/irc.v4"
)

// reauthManager is a manager as it stands after a SASL registration over
// TLS: sasl enabled, the connection marked secure.
func reauthManager(t *testing.T, sasl *SASLConfig, secure bool) *Manager {
	t.Helper()
	m, err := NewManager(Config{Addr: "irc.test:6697", TLS: true, Nick: "AlteredParadox", SASL: sasl})
	if err != nil {
		t.Fatal(err)
	}
	m.liveSecure = secure
	if sasl != nil {
		m.setCaps(map[string]bool{"sasl": true, "cap-notify": true})
	}
	return m
}

func capLine(sub, list string) *ircv4.Message {
	return ircv4.MustParseMessage(":srv CAP AlteredParadox " + sub + " :" + list)
}

// The sasl-3.2 sequence: services split (CAP DEL :sasl), return (CAP NEW),
// and we log back in — CAP REQ, then on the ACK the same AUTHENTICATE
// exchange as at registration.
func TestReauthAfterServicesReturn(t *testing.T) {
	m := reauthManager(t, &SASLConfig{Login: "acct", Password: "hunter2"}, true)

	if out := m.handleCapNotify(capLine("DEL", "sasl")); len(out) != 0 || m.CapEnabled("sasl") {
		t.Fatalf("DEL: out=%v enabled=%v", out, m.CapEnabled("sasl"))
	}
	out := m.handleCapNotify(capLine("NEW", "sasl=PLAIN,EXTERNAL"))
	if len(out) != 1 || out[0].String() != "CAP REQ sasl" {
		t.Fatalf("NEW: out = %v, want CAP REQ :sasl", out)
	}
	out = m.handleCapNotify(capLine("ACK", "sasl"))
	if len(out) != 1 || out[0].String() != "AUTHENTICATE PLAIN" {
		t.Fatalf("ACK: out = %v, want AUTHENTICATE PLAIN", out)
	}

	out, err := m.handleReauthLine(ircv4.MustParseMessage("AUTHENTICATE +"))
	if err != nil || len(out) != 1 {
		t.Fatalf("challenge: out=%v err=%v", out, err)
	}
	want := base64.StdEncoding.EncodeToString([]byte("acct\x00acct\x00hunter2"))
	if got := out[0].Param(0); got != want {
		t.Fatalf("PLAIN response = %q, want %q", got, want)
	}
	// 900 is informational; 903 completes the exchange.
	if out, err := m.handleReauthLine(ircv4.MustParseMessage(":srv 900 AlteredParadox n!u@h acct :You are now logged in as acct")); err != nil || len(out) != 0 || m.reauth == nil {
		t.Fatalf("900: out=%v err=%v reauth=%v", out, err, m.reauth)
	}
	if out, err := m.handleReauthLine(ircv4.MustParseMessage(":srv 903 AlteredParadox :SASL authentication successful")); err != nil || len(out) != 0 {
		t.Fatalf("903: out=%v err=%v", out, err)
	}
	if m.reauth != nil {
		t.Fatal("exchange still in flight after 903")
	}
	// A stray AUTHENTICATE afterwards is ignored.
	if out, err := m.handleReauthLine(ircv4.MustParseMessage("AUTHENTICATE +")); err != nil || len(out) != 0 {
		t.Fatalf("stray AUTHENTICATE: out=%v err=%v", out, err)
	}
}

// Re-authentication never runs where it must not: without SASL configured,
// over a cleartext connection, or more often than reauthMinInterval.
func TestReauthGates(t *testing.T) {
	// No SASL configured: sasl is not a capability we want at all.
	m := reauthManager(t, nil, true)
	if out := m.handleCapNotify(capLine("NEW", "sasl=PLAIN")); len(out) != 0 {
		t.Fatalf("no SASL config: NEW sent %v", out)
	}
	if out := m.handleCapNotify(capLine("ACK", "sasl")); len(out) != 0 || m.CapEnabled("sasl") {
		t.Fatalf("no SASL config: ACK out=%v enabled=%v", out, m.CapEnabled("sasl"))
	}

	// Cleartext connection: credentials are never sent.
	m = reauthManager(t, &SASLConfig{Login: "acct", Password: "hunter2"}, false)
	m.handleCapNotify(capLine("DEL", "sasl"))
	if out := m.handleCapNotify(capLine("NEW", "sasl=PLAIN")); len(out) != 0 {
		t.Fatalf("insecure: NEW sent %v", out)
	}
	if out := m.handleCapNotify(capLine("ACK", "sasl")); len(out) != 0 {
		t.Fatalf("insecure: unsolicited ACK sent %v", out)
	}

	// A flapping server gets one attempt per interval.
	m = reauthManager(t, &SASLConfig{Login: "acct", Password: "hunter2"}, true)
	m.handleCapNotify(capLine("DEL", "sasl"))
	m.handleCapNotify(capLine("NEW", "sasl=PLAIN"))
	if out := m.handleCapNotify(capLine("ACK", "sasl")); len(out) != 1 {
		t.Fatalf("first attempt: out = %v", out)
	}
	m.handleCapNotify(capLine("DEL", "sasl"))
	if m.reauth != nil {
		t.Fatal("DEL :sasl did not abandon the in-flight exchange")
	}
	if out := m.handleCapNotify(capLine("NEW", "sasl=PLAIN")); len(out) != 0 {
		t.Fatalf("flap within the interval: NEW sent %v", out)
	}
}

// The exchange starts only on the ACK of a CAP REQ :sasl we sent. A bare
// "CAP ACK :sasl" nobody asked for starts nothing and does not flip the
// capability on — however often the server alternates it with DEL — so a
// server cannot buy itself an exchange (and a SCRAM key derivation) at
// will, and a genuine announcement afterwards is still answered.
func TestReauthUnsolicitedACKStartsNothing(t *testing.T) {
	m := reauthManager(t, &SASLConfig{Login: "acct", Password: "hunter2"}, true)
	for i := 0; i < 5; i++ {
		m.handleCapNotify(capLine("DEL", "sasl"))
		if out := m.handleCapNotify(capLine("ACK", "sasl")); len(out) != 0 || m.reauth != nil || m.CapEnabled("sasl") {
			t.Fatalf("round %d: out = %v, reauth = %v, enabled = %v; want nothing", i, out, m.reauth, m.CapEnabled("sasl"))
		}
	}
	if out := m.handleCapNotify(capLine("NEW", "sasl=PLAIN")); len(out) != 1 || out[0].String() != "CAP REQ sasl" {
		t.Fatalf("genuine NEW afterwards: out = %v, want CAP REQ :sasl", out)
	}
	if out := m.handleCapNotify(capLine("ACK", "sasl")); len(out) != 1 || out[0].String() != "AUTHENTICATE PLAIN" {
		t.Fatalf("its ACK: out = %v, want AUTHENTICATE PLAIN", out)
	}
	// A NAK of our request closes it: a later bare ACK is unsolicited again.
	m.handleCapNotify(capLine("DEL", "sasl"))
	m.lastReauth = time.Time{}
	m.handleCapNotify(capLine("NEW", "sasl=PLAIN"))
	m.handleCapNotify(capLine("NAK", "sasl"))
	if out := m.handleCapNotify(capLine("ACK", "sasl")); len(out) != 0 || m.CapEnabled("sasl") {
		t.Fatalf("ACK after a NAK: out = %v, enabled = %v; want nothing", out, m.CapEnabled("sasl"))
	}
}

// A NAKed request takes its staged mechanism list with it, and a later
// announcement WITHOUT a list replaces any staged one: the next exchange
// must choose from what the server advertises now, not from a rejected list.
func TestReauthNAKClearsTheStagedMechanismList(t *testing.T) {
	// Auto mechanism: SCRAM when offered, PLAIN otherwise (or with no list).
	m := reauthManager(t, &SASLConfig{Login: "acct", Password: "hunter2"}, true)
	m.handleCapNotify(capLine("DEL", "sasl"))
	m.handleCapNotify(capLine("NEW", "sasl=SCRAM-SHA-256"))
	m.handleCapNotify(capLine("NAK", "sasl"))
	if _, staged := m.pendingCapVals["sasl"]; staged {
		t.Fatal("the NAKed request's mechanism list is still staged")
	}
	if out := m.handleCapNotify(capLine("NEW", "sasl")); len(out) != 1 {
		t.Fatalf("bare NEW after the NAK: out = %v, want CAP REQ :sasl", out)
	}
	if out := m.handleCapNotify(capLine("ACK", "sasl")); len(out) != 1 || out[0].String() != "AUTHENTICATE PLAIN" {
		t.Fatalf("ACK: out = %v, want AUTHENTICATE PLAIN (no list advertised), not the rejected SCRAM", out)
	}

	// Same when the stale list was never NAKed, only superseded.
	m = reauthManager(t, &SASLConfig{Login: "acct", Password: "hunter2"}, true)
	m.handleCapNotify(capLine("DEL", "sasl"))
	m.pendingCapVals["sasl"] = "SCRAM-SHA-256" // staged by an earlier announcement
	m.handleCapNotify(capLine("NEW", "sasl"))
	if out := m.handleCapNotify(capLine("ACK", "sasl")); len(out) != 1 || out[0].String() != "AUTHENTICATE PLAIN" {
		t.Fatalf("valueless NEW over a staged list: out = %v, want AUTHENTICATE PLAIN", out)
	}
}

// An announcement that arrives inside the interval is deferred, not
// dropped: services coming back may announce themselves exactly once. It is
// answered as soon as the interval has passed, and forgotten if sasl is
// withdrawn again first.
func TestReauthAnnouncementInsideTheIntervalIsDeferred(t *testing.T) {
	m := reauthManager(t, &SASLConfig{Login: "acct", Password: "hunter2"}, true)
	m.handleCapNotify(capLine("DEL", "sasl"))
	m.handleCapNotify(capLine("NEW", "sasl=PLAIN"))
	m.handleCapNotify(capLine("ACK", "sasl")) // first exchange: the interval starts
	m.handleCapNotify(capLine("DEL", "sasl"))

	if out := m.handleCapNotify(capLine("NEW", "sasl=PLAIN,EXTERNAL")); len(out) != 0 {
		t.Fatalf("NEW inside the interval: out = %v, want nothing yet", out)
	}
	if out := m.retryDeferredReauth(); len(out) != 0 {
		t.Fatalf("retry inside the interval: out = %v", out)
	}
	m.lastReauth = time.Now().Add(-reauthMinInterval - time.Second) // the interval passes
	out := m.retryDeferredReauth()
	if len(out) != 1 || out[0].String() != "CAP REQ sasl" {
		t.Fatalf("retry after the interval: out = %v, want CAP REQ :sasl", out)
	}
	if out := m.retryDeferredReauth(); len(out) != 0 {
		t.Fatalf("second retry: out = %v, want the deferral consumed", out)
	}
	if out := m.handleCapNotify(capLine("ACK", "sasl")); len(out) != 1 || out[0].String() != "AUTHENTICATE PLAIN" {
		t.Fatalf("ACK of the deferred request: out = %v, want AUTHENTICATE PLAIN", out)
	}

	// Withdrawn while deferred: nothing left to answer.
	m.handleCapNotify(capLine("DEL", "sasl"))
	m.handleCapNotify(capLine("NEW", "sasl=PLAIN")) // inside the new interval: deferred
	m.handleCapNotify(capLine("DEL", "sasl"))
	m.lastReauth = time.Now().Add(-reauthMinInterval - time.Second)
	if out := m.retryDeferredReauth(); len(out) != 0 {
		t.Fatalf("retry after sasl was withdrawn: out = %v", out)
	}
}

// A failed re-authentication is not fatal and is not retried: we stay
// connected, logged out, until the server announces sasl again.
func TestReauthFailureIsNotFatalOrRetried(t *testing.T) {
	m := reauthManager(t, &SASLConfig{Login: "acct", Password: "wrong"}, true)
	m.handleCapNotify(capLine("DEL", "sasl"))
	m.handleCapNotify(capLine("NEW", "sasl=PLAIN"))
	m.handleCapNotify(capLine("ACK", "sasl"))
	if _, err := m.handleReauthLine(ircv4.MustParseMessage("AUTHENTICATE +")); err != nil {
		t.Fatal(err)
	}
	if out, err := m.handleReauthLine(ircv4.MustParseMessage(":srv 908 AlteredParadox PLAIN :are available SASL mechanisms")); err != nil || len(out) != 0 || m.reauth == nil {
		t.Fatalf("908: out=%v err=%v", out, err)
	}
	out, err := m.handleReauthLine(ircv4.MustParseMessage(":srv 904 AlteredParadox :SASL authentication failed"))
	if err != nil || len(out) != 0 {
		t.Fatalf("904: out=%v err=%v, want no error and no retry", out, err)
	}
	if m.reauth != nil {
		t.Fatal("exchange still in flight after 904")
	}
}

// The configured mechanism is no longer offered: nothing is sent.
func TestReauthMechanismNotOffered(t *testing.T) {
	m := reauthManager(t, &SASLConfig{Mechanism: "PLAIN", Login: "acct", Password: "hunter2"}, true)
	m.handleCapNotify(capLine("DEL", "sasl"))
	m.handleCapNotify(capLine("NEW", "sasl=EXTERNAL"))
	if out := m.handleCapNotify(capLine("ACK", "sasl")); len(out) != 0 || m.reauth != nil {
		t.Fatalf("out=%v reauth=%v, want no exchange", out, m.reauth)
	}
}

// SCRAM's server-signature check holds after registration too: a 903
// before the server proved knowledge of the password, or a server-first
// message the mechanism rejects, tears the connection down.
func TestReauthSCRAMFailsClosed(t *testing.T) {
	cfg := &SASLConfig{Login: "acct", Password: "hunter2"}
	m := reauthManager(t, cfg, true)
	m.handleCapNotify(capLine("DEL", "sasl"))
	m.handleCapNotify(capLine("NEW", "sasl=SCRAM-SHA-256,PLAIN"))
	if out := m.handleCapNotify(capLine("ACK", "sasl")); len(out) != 1 || out[0].Param(0) != "SCRAM-SHA-256" {
		t.Fatalf("ACK: out = %v, want AUTHENTICATE SCRAM-SHA-256", out)
	}
	if _, err := m.handleReauthLine(ircv4.MustParseMessage("AUTHENTICATE +")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.handleReauthLine(ircv4.MustParseMessage(":srv 903 AlteredParadox :SASL authentication successful")); err == nil {
		t.Fatal("903 before SCRAM completed was accepted")
	}

	m = reauthManager(t, cfg, true)
	m.handleCapNotify(capLine("DEL", "sasl"))
	m.handleCapNotify(capLine("NEW", "sasl=SCRAM-SHA-256"))
	m.handleCapNotify(capLine("ACK", "sasl"))
	if _, err := m.handleReauthLine(ircv4.MustParseMessage("AUTHENTICATE +")); err != nil {
		t.Fatal(err)
	}
	bogus := base64.StdEncoding.EncodeToString([]byte("r=not-our-nonce,s=c2FsdA==,i=4096"))
	out, err := m.handleReauthLine(ircv4.MustParseMessage("AUTHENTICATE " + bogus))
	if err == nil {
		t.Fatal("a server-first with a foreign nonce was accepted")
	}
	if len(out) != 1 || out[0].String() != "AUTHENTICATE *" {
		t.Fatalf("abort = %v, want AUTHENTICATE *", out)
	}
}
