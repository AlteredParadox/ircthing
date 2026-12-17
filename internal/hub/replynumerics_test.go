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

package hub

import (
	"context"
	"strings"
	"testing"
	"time"

	"ircthing/internal/irc"

	ircv4 "gopkg.in/irc.v4"
)

func numericsHarness(t *testing.T) (*fakeConn, *Session, func(lines ...string)) {
	t.Helper()
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event, 32), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	t.Cleanup(s.Close)
	feed := func(lines ...string) {
		for _, l := range lines {
			conn.ch <- irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(l), Time: time.Now()}
		}
	}
	return conn, s, feed
}

// A WHOWAS entry is 314 followed by numerics it shares with WHOIS (312
// server + signoff time, 330, 338, 378) and ends with 369, never 318. They
// are reply lines — they must not open a WHOIS card that nothing closes,
// which used to strand the card, shadow a later real WHOIS of that nick,
// and after 64 of them swallow every WHOIS until reconnect.
func TestWhowasRepliesAreNotAWhoisCard(t *testing.T) {
	_, s, feed := numericsHarness(t)
	feed(
		":srv 314 AlteredParadox bob ~b old.host * :Bob",
		":srv 312 AlteredParadox bob irc.example :Thu Dec 17 2026",
		":srv 330 AlteredParadox bob bobacct :was logged in as",
		":srv 369 AlteredParadox bob :End of WHOWAS",
	)
	want := []string{"bob ~b old.host * Bob", "bob irc.example Thu Dec 17 2026", "bob bobacct was logged in as", "bob End of WHOWAS"}
	for _, w := range want {
		if got := decode[ServerInfoData](t, recv(t, s, "server_info")).Text; got != w {
			t.Fatalf("WHOWAS line = %q, want %q", got, w)
		}
	}

	// A real WHOIS of the same nick afterwards builds a clean card: nothing
	// left over from the WHOWAS, and its own 312 is a card field again.
	feed(
		":srv 311 AlteredParadox bob ~b new.host * :Bob",
		":srv 312 AlteredParadox bob irc.example :Example server",
		":srv 318 AlteredParadox bob :End of /WHOIS list",
	)
	card := decode[WhoisData](t, recv(t, s, "whois"))
	if card.Host != "new.host" || card.Server != "irc.example" || card.Account != "" {
		t.Fatalf("card after WHOWAS = %+v", card)
	}
	expectSilence(t, s)
}

// 276 (certificate fingerprint), 320 ("special") and 379 (user modes) are
// part of the WHOIS reply and appear on the card instead of vanishing.
func TestWhoisFreeTextLines(t *testing.T) {
	_, s, feed := numericsHarness(t)
	feed(
		":srv 311 AlteredParadox bob ~b host * :Bob",
		":srv 276 AlteredParadox bob :has client certificate fingerprint abc123",
		":srv 320 AlteredParadox bob :is identified for this nick",
		":srv 379 AlteredParadox bob :is using modes +ix",
		":srv 318 AlteredParadox bob :End of /WHOIS list",
	)
	card := decode[WhoisData](t, recv(t, s, "whois"))
	got := strings.Join(card.Info, " | ")
	if got != "has client certificate fingerprint abc123 | is identified for this nick | is using modes +ix" {
		t.Fatalf("card info = %q", got)
	}
}

// An accumulation whose terminator never comes is dropped after
// whoisTimeout, so withheld 318s cannot fill the 64-card bound for good.
func TestWhoisAccumulationTimesOut(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{name: "libera", nick: "AlteredParadox"}
	whois := make(map[string]*WhoisData)
	at := func(ts time.Time, line string) irc.Event {
		return irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: ts}
	}
	start := time.Now()
	h.accumulateWhois(conn, at(start, ":srv 311 AlteredParadox stuck u h * :never finishes"), whois)
	h.accumulateWhois(conn, at(start, ":srv 314 AlteredParadox gone u h * :never finishes either"), whois)
	if len(whois) != 2 {
		t.Fatalf("open accumulations = %d, want 2", len(whois))
	}
	h.accumulateWhois(conn, at(start.Add(whoisTimeout+time.Second), ":srv 311 AlteredParadox fresh u h * :new"), whois)
	if len(whois) != 1 || whois["fresh"] == nil {
		t.Fatalf("after the timeout: %d accumulations, want only the fresh one", len(whois))
	}
}

// The timeout also applies when the NEXT reply is for the same nick: a
// WHOIS that never finished must not be continued by a later one, leaking
// its account, flags and extra lines into the new card — nor swallow a
// WHOWAS for that nick, nor be flushed by a late 318.
func TestWhoisStaleEntryIsNotReusedForTheSameNick(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{name: "libera", nick: "AlteredParadox"}
	s := h.NewSession()
	defer s.Close()
	whois := make(map[string]*WhoisData)
	start := time.Now()
	at := func(d time.Duration, line string) bool {
		return h.accumulateWhois(conn, irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: start.Add(d)}, whois)
	}
	// A WHOIS of bob that never gets its 318.
	at(0, ":srv 311 AlteredParadox bob ~b old.host * :Bob")
	at(0, ":srv 330 AlteredParadox bob oldacct :is logged in as")
	at(0, ":srv 313 AlteredParadox bob :is an IRC operator")
	at(0, ":srv 320 AlteredParadox bob :is identified for this nick")

	// Over a minute later, a fresh WHOIS of the same nick: a clean card.
	later := whoisTimeout + time.Second
	at(later, ":srv 311 AlteredParadox bob ~b new.host * :Bob")
	at(later, ":srv 318 AlteredParadox bob :End of /WHOIS list")
	card := decode[WhoisData](t, recv(t, s, "whois"))
	if card.Host != "new.host" || card.Account != "" || card.Operator || len(card.Info) != 0 {
		t.Fatalf("card built on a stale entry: %+v", card)
	}

	// A stale entry is not flushed by a late terminator either...
	at(0, ":srv 311 AlteredParadox carol ~c host * :Carol")
	at(later, ":srv 318 AlteredParadox carol :End of /WHOIS list")
	expectSilence(t, s)
	// ...and does not swallow a WHOWAS for that nick: its 314 and 312 are
	// reply lines again, not fields of the stale card.
	at(0, ":srv 311 AlteredParadox dave ~d host * :Dave")
	if at(later, ":srv 314 AlteredParadox dave ~d old.host * :Dave") {
		t.Fatal("the WHOWAS 314 was consumed")
	}
	if at(later, ":srv 312 AlteredParadox dave irc.example :Thu Dec 17 2026") {
		t.Fatal("the WHOWAS 312 was swallowed by the stale WHOIS card")
	}
}

// Only the identity line (311) opens a card. Details that arrive with no
// card open — the tail of a WHOIS that timed out — are shown as reply lines,
// and the terminator that follows publishes nothing: a card with no identity
// would be a partial result passed off as a whole one.
func TestWhoisLateDetailsDoNotOpenACard(t *testing.T) {
	_, s, feed := numericsHarness(t)
	for _, c := range []struct{ line, want string }{
		{":srv 330 AlteredParadox bob bobacct :is logged in as", "bob bobacct is logged in as"},
		{":srv 317 AlteredParadox bob 42 1797500000 :seconds idle, signon time", "bob 42 1797500000 seconds idle, signon time"},
	} {
		feed(c.line)
		if got := decode[ServerInfoData](t, recv(t, s, "server_info")).Text; got != c.want {
			t.Fatalf("%s: server_info = %q, want %q", c.line, got, c.want)
		}
	}
	feed(":srv 318 AlteredParadox bob :End of /WHOIS list")
	expectSilence(t, s)

	// A normal WHOIS afterwards is a whole card of its own.
	feed(":srv 311 AlteredParadox bob ~b host * :Bob")
	feed(":srv 330 AlteredParadox bob bobacct :is logged in as")
	feed(":srv 318 AlteredParadox bob :End of /WHOIS list")
	if card := decode[WhoisData](t, recv(t, s, "whois")); card.Nick != "bob" || card.Host != "host" || card.Account != "bobacct" {
		t.Fatalf("card = %+v", card)
	}
}

// Invite-exception and ban-exception list replies ("/mode #chan I", "e")
// are shown like the ban list, whatever trailing parameters they carry
// (346 gained optional <who> <set-ts> in Modern IRC, 2026-08).
func TestExceptionListNumericsAreShown(t *testing.T) {
	_, s, feed := numericsHarness(t)
	cases := []struct{ line, want string }{
		{":srv 346 AlteredParadox #go *!*@trusted op!u@h 1797500000", "#go *!*@trusted op!u@h 1797500000"},
		{":srv 347 AlteredParadox #go :End of channel invite list", "#go End of channel invite list"},
		{":srv 348 AlteredParadox #go *!*@exempt", "#go *!*@exempt"},
		{":srv 349 AlteredParadox #go :End of channel exception list", "#go End of channel exception list"},
	}
	for _, c := range cases {
		feed(c.line)
		if got := decode[ServerInfoData](t, recv(t, s, "server_info")).Text; got != c.want {
			t.Fatalf("%s: server_info = %q, want %q", c.line, got, c.want)
		}
	}
}
