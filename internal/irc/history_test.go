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
	"net"
	"testing"
	"time"
)

// The three request shapes beyond the reconnect resume (AFTER): BEFORE for
// paging back past the local store, LATEST * for a target we hold nothing
// of, and TARGETS, whose selectors "MUST be timestamps and not msgids".
// (draft/chathistory, https://ircv3.net/specs/extensions/chathistory,
// fetched 2026-12-17.)
func TestManagerHistoryBeforeLatestTargets(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))
	s := accept(t, conns)
	s.registerCaps("AlteredParadox", "draft/chathistory batch server-time message-tags")
	waitState(t, m, StateRegistered)

	if !m.RequestHistoryBefore("#go", HistoryAnchor{Ms: 1752570000000, MsgID: "abc123"}) {
		t.Fatal("BEFORE was not queued")
	}
	if got := s.readCmd("CHATHISTORY").String(); got != "CHATHISTORY BEFORE #go msgid=abc123 100" {
		t.Fatalf("wire = %q", got)
	}
	m.RequestHistoryBefore("#go", HistoryAnchor{Ms: 1752570000000})
	if got := s.readCmd("CHATHISTORY").String(); got != "CHATHISTORY BEFORE #go timestamp=2025-07-15T09:00:00.000Z 100" {
		t.Fatalf("wire = %q", got)
	}

	if !m.RequestHistoryLatest("carol") {
		t.Fatal("LATEST was not queued")
	}
	if got := s.readCmd("CHATHISTORY").String(); got != "CHATHISTORY LATEST carol * 100" {
		t.Fatalf("wire = %q", got)
	}

	if !m.RequestHistoryTargets(1752570000000, 1752573600000) {
		t.Fatal("TARGETS was not queued")
	}
	if got := s.readCmd("CHATHISTORY").String(); got != "CHATHISTORY TARGETS timestamp=2025-07-15T09:00:00.000Z timestamp=2025-07-15T10:00:00.000Z 100" {
		t.Fatalf("wire = %q", got)
	}
}

// Without the capability nothing is sent and every request reports "not
// queued", so the hub does not wait for a reply that cannot come.
func TestManagerHistoryRequestsNeedTheCap(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))
	s := accept(t, conns)
	s.register("AlteredParadox") // no draft/chathistory
	waitState(t, m, StateRegistered)

	if m.RequestChatHistory("#go", HistoryAnchor{Ms: 1000}) || m.RequestHistoryBefore("#go", HistoryAnchor{Ms: 1000}) ||
		m.RequestHistoryLatest("#go") || m.RequestHistoryTargets(1, 2) {
		t.Fatal("a CHATHISTORY request was reported queued without the capability")
	}
	if err := m.Send(newMsg("PRIVMSG", "#go", "marker")); err != nil {
		t.Fatal(err)
	}
	if got := s.readCmd("PRIVMSG").Trailing(); got != "marker" {
		t.Fatalf("next line on the wire = %q, want the marker", got)
	}
}

// The timestamp selector of a point to page from. An ordinary message is
// formatted exactly as before; one from a leap second names the leap second
// itself, formatted from numbers.
func TestHistoryAnchorTimestamp(t *testing.T) {
	pinned := time.Date(2016, 12, 31, 23, 59, 59, 999_000_000, time.UTC).UnixMilli()
	for _, tc := range []struct {
		a    HistoryAnchor
		want string
	}{
		{HistoryAnchor{Ms: 1752570000000}, "timestamp=2025-07-15T09:00:00.000Z"},
		{HistoryAnchor{Ms: 1752570000000, MsgID: "abc"}, "timestamp=2025-07-15T09:00:00.000Z"},
		{HistoryAnchor{Ms: pinned}, "timestamp=2016-12-31T23:59:59.999Z"},
		{HistoryAnchor{Ms: pinned, Leap: true, LeapMilli: 419}, "timestamp=2016-12-31T23:59:60.419Z"},
		{HistoryAnchor{Ms: pinned, Leap: true}, "timestamp=2016-12-31T23:59:60.000Z"},
		// Nonsense is not turned into a selector: the stored time is used.
		{HistoryAnchor{Ms: 1752570000000, Leap: true, LeapMilli: 419}, "timestamp=2025-07-15T09:00:00.000Z"},
		{HistoryAnchor{Ms: pinned, Leap: true, LeapMilli: 1000}, "timestamp=2016-12-31T23:59:59.999Z"},
		{HistoryAnchor{Ms: pinned, Leap: true, LeapMilli: -1}, "timestamp=2016-12-31T23:59:59.999Z"},
	} {
		if got := tc.a.timestamp(); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.a, got, tc.want)
		}
	}
}
