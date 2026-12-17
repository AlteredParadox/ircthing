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
	"fmt"
	"testing"
	"time"

	"ircthing/internal/irc"

	ircv4 "gopkg.in/irc.v4"
)

// histHarness drives chathistory replay batches for #go through a running
// hub with a 2-message page size and reports the follow-up requests made.
type histHarness struct {
	t    *testing.T
	conn *fakeConn
	s    *Session
}

func newHistHarness(t *testing.T) *histHarness {
	t.Helper()
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event, 16), name: "libera", nick: "AlteredParadox", pageSize: 2}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	t.Cleanup(s.Close)
	return &histHarness{t: t, conn: conn, s: s}
}

// batch replays lines (each already carrying its own tags except batch=)
// inside one chathistory batch; openTags is the BATCH line's tag prefix.
func (hh *histHarness) batch(ref, openTags string, lines ...string) {
	hh.t.Helper()
	ev := func(line string) irc.Event {
		return irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
	}
	hh.conn.ch <- ev(openTags + ":srv BATCH +" + ref + " chathistory #go")
	for _, l := range lines {
		hh.conn.ch <- ev("@batch=" + ref + ";" + l)
	}
	hh.conn.ch <- ev(":srv BATCH -" + ref)
	recv(hh.t, hh.s, "history_changed", "event", "state", "redact")
}

// reqs waits for exactly n follow-up requests (and that no more arrive).
func (hh *histHarness) reqs(n int, what string) []string {
	hh.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(hh.conn.histReqs()) < n && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond) // a surplus request would land here
	got := hh.conn.histReqs()
	if len(got) != n {
		hh.t.Fatalf("%s: requests = %v, want %d", what, got, n)
	}
	return got
}

func histMsg(id string, sec int, text string) string {
	return fmt.Sprintf("msgid=%s;time=2026-07-15T00:00:%02d.000Z :bob!u@h PRIVMSG #go :%s", id, sec, text)
}

func histAnchor(sec int, id string) string {
	return fmt.Sprintf("#go@%d@%s", time.Date(2026, 7, 15, 0, 0, sec, 0, time.UTC).UnixMilli(), id)
}

// draft/chathistory-end on the BATCH open: "trying to request the next page
// of results will return an empty batch" — so a full page carrying it is
// not followed up.
func TestChathistoryEndTagStopsPaging(t *testing.T) {
	hh := newHistHarness(t)
	hh.batch("r1", "@draft/chathistory-end ", histMsg("a", 1, "one"), histMsg("b", 2, "two"))
	hh.reqs(0, "full page with draft/chathistory-end")
}

// Once the server has shown it sends the tag, the tag decides: a short page
// without it means more history follows ("servers MAY return more or
// fewer"), and only an empty page stops. A server that never sends the tag
// keeps the full-page heuristic (TestPaginatedBackfill).
func TestChathistoryShortPageContinuesWhenServerUsesEndTag(t *testing.T) {
	hh := newHistHarness(t)
	hh.batch("r1", "@draft/chathistory-end ", histMsg("a", 1, "one"))
	hh.reqs(0, "end-tagged page")

	hh.batch("r2", "", histMsg("c", 3, "three")) // short, no tag
	if got := hh.reqs(1, "short page, tag-sending server"); got[0] != histAnchor(3, "c") {
		t.Fatalf("follow-up = %q, want %q", got[0], histAnchor(3, "c"))
	}
	hh.batch("r3", "") // empty, no tag: nothing to anchor on
	hh.reqs(1, "empty page")
}

// draft/chathistory-context lines (a react/redact the server attaches to
// its parent) "MUST NOT be counted towards the message limit" and must not
// become the resume anchor — their own time can be far past the parent's.
func TestChathistoryContextLinesNeitherCountNorAnchor(t *testing.T) {
	hh := newHistHarness(t)
	ctxLine := "draft/chathistory-context;msgid=x;time=2026-07-15T00:00:50.000Z :amy!u@h TAGMSG #go"

	// One real message plus a context line is NOT a full 2-message page.
	hh.batch("r1", "", histMsg("a", 1, "one"), ctxLine)
	hh.reqs(0, "one message + one context line")

	// Two real messages are; the anchor is the last REAL message even though
	// a context line follows it.
	hh.batch("r2", "", histMsg("b", 2, "two"), histMsg("c", 3, "three"), ctxLine)
	if got := hh.reqs(1, "full page ending in a context line"); got[0] != histAnchor(3, "c") {
		t.Fatalf("follow-up = %q, want %q", got[0], histAnchor(3, "c"))
	}
}

// A replayed line without a server-time tag counts towards the page but
// cannot be the anchor: its fallback time is "now", and AFTER now skips the
// rest of the gap. Time and msgid come from the same line.
func TestChathistoryAnchorNeedsServerTime(t *testing.T) {
	hh := newHistHarness(t)
	hh.batch("r1", "", histMsg("a", 1, "one"), "msgid=untimed :bob!u@h PRIVMSG #go :no time tag")
	if got := hh.reqs(1, "full page ending in an untimed line"); got[0] != histAnchor(1, "a") {
		t.Fatalf("follow-up = %q, want %q", got[0], histAnchor(1, "a"))
	}
}
