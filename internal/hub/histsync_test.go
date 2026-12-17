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
	"strconv"
	"strings"
	"testing"
	"time"

	"ircthing/internal/irc"
	"ircthing/internal/store"

	ircv4 "gopkg.in/irc.v4"
)

// syncHarness is a running hub on a chathistory-capable fake connection.
type syncHarness struct {
	t    *testing.T
	h    *Hub
	conn *fakeConn
	s    *Session
	ctx  context.Context
}

func newSyncHarness(t *testing.T) *syncHarness {
	t.Helper()
	h := newTestHub(t)
	conn := &fakeConn{
		ch: make(chan irc.Event, 32), name: "libera", nick: "AlteredParadox", pageSize: 2,
		caps: map[string]bool{"draft/chathistory": true},
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	t.Cleanup(s.Close)
	return &syncHarness{t: t, h: h, conn: conn, s: s, ctx: ctx}
}

func (sh *syncHarness) feed(lines ...string) {
	for _, l := range lines {
		sh.conn.ch <- irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(l), Time: time.Now()}
	}
}

// other waits for n BEFORE/LATEST/TARGETS requests in total.
func (sh *syncHarness) other(n int, what string) []string {
	sh.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(sh.conn.histOtherReqs()) < n && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond) // a surplus request would land here
	got := sh.conn.histOtherReqs()
	if len(got) != n {
		sh.t.Fatalf("%s: requests = %v, want %d", what, got, n)
	}
	return got
}

func (sh *syncHarness) seed(buffer, msgid string, ms int64) {
	sh.t.Helper()
	if _, err := sh.h.store.Append(sh.ctx, "libera", buffer, store.Message{
		Time: time.UnixMilli(ms), MsgID: msgid, Sender: "bob", Command: "PRIVMSG", Raw: ":bob!u@h PRIVMSG " + buffer + " :seed",
	}); err != nil {
		sh.t.Fatal(err)
	}
}

// Joining a channel we hold no history of fetches its latest page (LATEST
// *). That page is not paged forward even when full, and — having been said
// before we were looking — does not count as unread.
func TestFirstJoinFetchesLatest(t *testing.T) {
	sh := newSyncHarness(t)
	sh.feed(":AlteredParadox!u@h JOIN #new")
	if got := sh.other(1, "first join"); got[0] != "LATEST #new" {
		t.Fatalf("request = %q, want LATEST #new", got[0])
	}
	if got := sh.conn.histReqs(); len(got) != 0 {
		t.Fatalf("first join also sent AFTER: %v", got)
	}

	sh.feed(
		":srv BATCH +l1 chathistory #new",
		"@batch=l1;msgid=a;time=2026-07-15T00:00:01.000Z :bob!u@h PRIVMSG #new :one",
		"@batch=l1;msgid=b;time=2026-07-15T00:00:02.000Z :bob!u@h PRIVMSG #new :two",
		":srv BATCH -l1",
	)
	recv(t, sh.s, "history_changed", "event", "members_changed")
	time.Sleep(20 * time.Millisecond)
	if got := sh.conn.histReqs(); len(got) != 0 {
		t.Fatalf("a full LATEST page was followed by AFTER: %v", got)
	}
	mk, err := sh.h.store.ReadMarker(sh.ctx, "libera", "#new")
	if err != nil || mk.UnixMilli() != time.Date(2026, 7, 15, 0, 0, 2, 0, time.UTC).UnixMilli() {
		t.Fatalf("read marker = %v (err %v), want the newest replayed message", mk, err)
	}

	// A channel WITH stored history resumes with AFTER instead.
	sh.seed("#old", "seed", 5000)
	sh.feed(":AlteredParadox!u@h JOIN #old")
	deadline := time.Now().Add(5 * time.Second)
	for len(sh.conn.histReqs()) == 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := sh.conn.histReqs(); len(got) != 1 || got[0] != "#old@5000@seed" {
		t.Fatalf("rejoin of a known channel: AFTER requests = %v", got)
	}
	sh.other(1, "known channel must not LATEST")
}

// With draft/read-marker the read position belongs to the account and the
// server reports it after the JOIN: the first-join page must not invent a
// newer local one, or this device would sit ahead of the others for good.
func TestFirstJoinLeavesSharedReadMarkerAlone(t *testing.T) {
	sh := newSyncHarness(t)
	sh.conn.caps["draft/read-marker"] = true
	sh.feed(":AlteredParadox!u@h JOIN #new")
	sh.other(1, "first join")
	sh.feed(
		":srv BATCH +l1 chathistory #new",
		"@batch=l1;msgid=a;time=2026-07-15T00:00:01.000Z :bob!u@h PRIVMSG #new :one",
		":srv BATCH -l1",
	)
	recv(t, sh.s, "history_changed", "event", "members_changed")
	if mk, err := sh.h.store.ReadMarker(sh.ctx, "libera", "#new"); err != nil || !mk.IsZero() {
		t.Fatalf("read marker = %v (err %v), want none", mk, err)
	}
}

// register drives the hub through registration and the end of the welcome
// burst, which starts query backfill and the TARGETS request.
func (sh *syncHarness) register() {
	sh.conn.ch <- irc.Event{Network: "libera", Kind: irc.EventState, State: irc.StateRegistered}
	sh.feed(":srv 376 AlteredParadox :End of /MOTD")
}

// CHATHISTORY TARGETS at registration discovers a direct-message
// conversation we hold no buffer for and fetches its latest page; channels,
// known buffers and our own nick are left alone. The window's upper bound is
// persisted as the next window's start only once the server has answered.
func TestTargetsDiscoversUnknownQueries(t *testing.T) {
	sh := newSyncHarness(t)
	sh.seed("bob", "pm", 4000)
	before := time.Now().UnixMilli()
	sh.register()

	got := sh.other(1, "registration")
	f := strings.Fields(got[0])
	if len(f) != 3 || f[0] != "TARGETS" {
		t.Fatalf("request = %q, want TARGETS <from> <to>", got[0])
	}
	from, _ := strconv.ParseInt(f[1], 10, 64)
	to, _ := strconv.ParseInt(f[2], 10, 64)
	if to < before || from != to-targetsLookback.Milliseconds() {
		t.Fatalf("first-ever window = [%d, %d], want a %v lookback ending now", from, to, targetsLookback)
	}
	if v, _ := sh.h.store.Setting(sh.ctx, targetsSettingKey("libera")); v != "" {
		t.Fatalf("watermark saved before the server answered: %q", v)
	}

	sh.feed(
		"@draft/chathistory-end :srv BATCH +t1 draft/chathistory-targets",
		"@batch=t1 :srv CHATHISTORY TARGETS #go 2026-07-15T00:00:01.000Z",
		"@batch=t1 :srv CHATHISTORY TARGETS BOB 2026-07-15T00:00:02.000Z",
		"@batch=t1 :srv CHATHISTORY TARGETS AlteredParadox 2026-07-15T00:00:03.000Z",
		"@batch=t1 :srv CHATHISTORY TARGETS carol 2026-07-15T00:00:04.000Z",
		"@batch=t1 :bob!u@h PRIVMSG AlteredParadox :not a targets line",
		":srv BATCH -t1",
	)
	if got := sh.other(2, "targets reply"); got[1] != "LATEST carol" {
		t.Fatalf("discovery request = %q, want LATEST carol", got[1])
	}
	if v, _ := sh.h.store.Setting(sh.ctx, targetsSettingKey("libera")); v != f[2] {
		t.Fatalf("watermark = %q, want the window's upper bound %s", v, f[2])
	}
	if m, _ := sh.h.store.Latest(sh.ctx, "libera", "AlteredParadox", 5); len(m) != 0 {
		t.Fatalf("a stray line in the targets batch was persisted: %+v", m)
	}

	// The LATEST reply creates the query buffer and stays unread.
	sh.feed(
		":srv BATCH +l1 chathistory carol",
		"@batch=l1;msgid=c1;time=2026-07-15T00:00:04.000Z :carol!u@h PRIVMSG AlteredParadox :are you there?",
		":srv BATCH -l1",
	)
	for {
		if d := decode[HistoryChangedData](t, recv(t, sh.s, "history_changed", "state", "server_info")); d.Buffer == "carol" {
			break
		}
	}
	if m, _ := sh.h.store.Latest(sh.ctx, "libera", "carol", 5); len(m) != 1 {
		t.Fatalf("discovered conversation not stored: %+v", m)
	}
	if mk, _ := sh.h.store.ReadMarker(sh.ctx, "libera", "carol"); !mk.IsZero() {
		t.Fatalf("a discovered direct message was marked read (%v)", mk)
	}

	// The next registration's window starts at the saved watermark (minus
	// the skew overlap), not at the lookback.
	sh.conn.ch <- irc.Event{Network: "libera", Kind: irc.EventState, State: irc.StateConnecting}
	sh.register()
	got = sh.other(3, "second registration")
	f2 := strings.Fields(got[2])
	from2, _ := strconv.ParseInt(f2[1], 10, 64)
	if from2 != to-targetsOverlap.Milliseconds() {
		t.Fatalf("second window starts at %d, want watermark %d minus the overlap", from2, to)
	}
}

// A TARGETS reply that filled the page without draft/chathistory-end may
// have been cut short (the listing runs oldest-first), so the watermark
// only advances to the newest target time it covered; the next registration
// continues from there instead of skipping the rest.
func TestTargetsWatermarkStopsAtATruncatedReply(t *testing.T) {
	sh := newSyncHarness(t)
	set := func(until int64) {
		sh.h.mu.Lock()
		sh.h.histStateLocked("libera").targetsUntil = until
		sh.h.mu.Unlock()
	}
	watermark := func() string {
		v, _ := sh.h.store.Setting(sh.ctx, targetsSettingKey("libera"))
		return v
	}
	ps := sh.conn.HistoryPageSize()

	set(9000)
	sh.h.finishTargets(sh.ctx, sh.conn, &histBatch{kind: histTargets, count: ps, lastTS: 4000})
	if got := watermark(); got != "4000" {
		t.Fatalf("full page, no end tag: watermark = %q, want 4000", got)
	}
	set(9000)
	sh.h.finishTargets(sh.ctx, sh.conn, &histBatch{kind: histTargets, count: ps, lastTS: 4000, end: true})
	if got := watermark(); got != "9000" {
		t.Fatalf("full page with end tag: watermark = %q, want 9000", got)
	}
	// A targets batch we did not ask for moves nothing.
	sh.h.finishTargets(sh.ctx, sh.conn, &histBatch{kind: histTargets, count: 1, lastTS: 100})
	if got := watermark(); got != "9000" {
		t.Fatalf("unsolicited batch: watermark = %q, want 9000", got)
	}
}

// fetch_older issues BEFORE anchored at the oldest stored message; the
// reply is announced as history_older (not history_changed — nothing a
// client has loaded is invalidated), and an empty reply marks the buffer
// exhausted so the offer disappears.
func TestFetchOlderPagesUpstream(t *testing.T) {
	sh := newSyncHarness(t)
	sh.seed("#go", "new", 9000)
	sh.seed("#go", "old", 5000)

	page := func() HistoryData {
		sh.s.Handle(sh.ctx, request(t, "get_history", 1, HistoryReq{Network: "libera", Buffer: "#go"}))
		return decode[HistoryData](t, recv(t, sh.s, "history"))
	}
	if p := page(); p.HasMore || !p.UpstreamMore || p.UpstreamPending {
		t.Fatalf("local top: %+v, want upstream_more and nothing pending", p)
	}

	sh.s.Handle(sh.ctx, request(t, "fetch_older", 2, FetchOlderReq{Network: "libera", Buffer: "#go"}))
	recv(t, sh.s, "ok")
	if got := sh.other(1, "fetch_older"); got[0] != "BEFORE #go@5000@old" {
		t.Fatalf("request = %q, want BEFORE at the oldest stored message", got[0])
	}
	if p := page(); !p.UpstreamPending {
		t.Fatalf("while fetching: %+v, want upstream_pending", p)
	}
	// A second click while one is in flight does not send again.
	sh.s.Handle(sh.ctx, request(t, "fetch_older", 3, FetchOlderReq{Network: "libera", Buffer: "#go"}))
	recv(t, sh.s, "ok")
	sh.other(1, "duplicate fetch_older")

	sh.feed(
		":srv BATCH +b1 chathistory #go",
		"@batch=b1;msgid=o1;time=1970-01-01T00:00:01.000Z :bob!u@h PRIVMSG #go :older one",
		"@batch=b1;msgid=o2;time=1970-01-01T00:00:02.000Z :bob!u@h PRIVMSG #go :older two",
		":srv BATCH -b1",
	)
	older := decode[HistoryOlderData](t, recv(t, sh.s, "history_older"))
	if older.Buffer != "#go" || older.Count != 2 || !older.More {
		t.Fatalf("history_older = %+v, want 2 messages and more", older)
	}
	if got := sh.conn.histReqs(); len(got) != 0 {
		t.Fatalf("a full BEFORE page was followed by AFTER: %v", got)
	}

	// The next fetch anchors at the new oldest row; an empty reply ends it.
	sh.s.Handle(sh.ctx, request(t, "fetch_older", 4, FetchOlderReq{Network: "libera", Buffer: "#go"}))
	recv(t, sh.s, "ok")
	if got := sh.other(2, "second fetch_older"); got[1] != "BEFORE #go@1000@o1" {
		t.Fatalf("second request = %q", got[1])
	}
	sh.feed(":srv BATCH +b2 chathistory #go", ":srv BATCH -b2")
	if older := decode[HistoryOlderData](t, recv(t, sh.s, "history_older")); older.Count != 0 || older.More {
		t.Fatalf("empty reply: history_older = %+v", older)
	}
	sh.s.Handle(sh.ctx, request(t, "fetch_older", 5, FetchOlderReq{Network: "libera", Buffer: "#go"}))
	if got := decode[ErrorData](t, recv(t, sh.s, "error")); got.Code != "no_more_history" {
		t.Fatalf("after exhaustion: error code = %q", got.Code)
	}
	sh.s.Handle(sh.ctx, request(t, "get_history", 6, HistoryReq{Network: "libera", Buffer: "#go", Before: &Cursor{TS: 1000, ID: 0}}))
	if p := decode[HistoryData](t, recv(t, sh.s, "history")); p.UpstreamMore {
		t.Fatalf("exhausted buffer still offers upstream history: %+v", p)
	}
}

// A FAIL for the BEFORE ends the fetch; the server buffer and a network
// without chathistory never offer one; a request that cannot be queued
// leaves no stale "in flight" state behind.
func TestFetchOlderFailureModes(t *testing.T) {
	sh := newSyncHarness(t)
	sh.seed("#go", "old", 5000)
	sh.seed("*", "", 6000)

	sh.s.Handle(sh.ctx, request(t, "fetch_older", 1, FetchOlderReq{Network: "libera", Buffer: "*"}))
	if got := decode[ErrorData](t, recv(t, sh.s, "error")); got.Code != "unavailable" {
		t.Fatalf("server buffer: error code = %q", got.Code)
	}

	sh.conn.mu.Lock()
	sh.conn.histRefuse = true
	sh.conn.mu.Unlock()
	sh.s.Handle(sh.ctx, request(t, "fetch_older", 2, FetchOlderReq{Network: "libera", Buffer: "#go"}))
	if got := decode[ErrorData](t, recv(t, sh.s, "error")); got.Code != "send_failed" {
		t.Fatalf("unqueued request: error code = %q", got.Code)
	}
	if more, pending := sh.h.upstreamOlder("libera", "#go"); !more || pending {
		t.Fatalf("after a failed send: more=%v pending=%v, want offer intact and nothing pending", more, pending)
	}
	sh.conn.mu.Lock()
	sh.conn.histRefuse = false
	sh.conn.mu.Unlock()

	sh.s.Handle(sh.ctx, request(t, "fetch_older", 3, FetchOlderReq{Network: "libera", Buffer: "#go"}))
	recv(t, sh.s, "ok")
	sh.feed(":srv FAIL CHATHISTORY INVALID_TARGET BEFORE #go :Messages could not be retrieved")
	if older := decode[HistoryOlderData](t, recv(t, sh.s, "history_older", "server_info")); older.Buffer != "#go" || older.More {
		t.Fatalf("after FAIL: history_older = %+v", older)
	}
	if more, pending := sh.h.upstreamOlder("libera", "#go"); more || pending {
		t.Fatalf("after FAIL: more=%v pending=%v, want exhausted", more, pending)
	}
}

// Two outstanding requests for one target are answered in order: the first
// reply is the resume page (announced, and paged on), the second the
// user's older page.
func TestHistoryRepliesPairWithRequestsInOrder(t *testing.T) {
	sh := newSyncHarness(t)
	sh.seed("#go", "seed", 5000)
	sh.feed(":AlteredParadox!u@h JOIN #go") // AFTER #go
	deadline := time.Now().Add(5 * time.Second)
	for len(sh.conn.histReqs()) == 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	sh.s.Handle(sh.ctx, request(t, "fetch_older", 1, FetchOlderReq{Network: "libera", Buffer: "#go"}))
	recv(t, sh.s, "ok", "event", "members_changed")

	sh.feed(
		":srv BATCH +a1 chathistory #go",
		"@batch=a1;msgid=n1;time=2026-07-15T00:00:01.000Z :bob!u@h PRIVMSG #go :newer",
		":srv BATCH -a1",
	)
	recv(t, sh.s, "history_changed", "event", "members_changed")
	sh.feed(
		":srv BATCH +b1 chathistory #go",
		"@batch=b1;msgid=o1;time=1970-01-01T00:00:01.000Z :bob!u@h PRIVMSG #go :older",
		":srv BATCH -b1",
	)
	if older := decode[HistoryOlderData](t, recv(t, sh.s, "history_older")); older.Count != 1 {
		t.Fatalf("second reply: history_older = %+v", older)
	}
}
