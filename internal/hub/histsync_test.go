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
	"sync"
	"testing"
	"time"

	"ircthing/internal/irc"
	"ircthing/internal/store"

	"fmt"
	ircv4 "gopkg.in/irc.v4"
	"slices"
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
// known buffers and our own nick are left alone. The watermark is saved only
// when the reply has ended AND the discovered page has arrived, and it is
// the SERVER's time of the newest target dealt with.
func TestTargetsDiscoversUnknownQueries(t *testing.T) {
	sh := newSyncHarness(t)
	sh.conn.pageSize = 100 // these replies are short pages: no further TARGETS (see TestTargetsPagesAreFollowed)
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
	wantFrom := before - targetsLookback.Milliseconds()
	if from < wantFrom || from > wantFrom+5000 || to < before {
		t.Fatalf("first-ever window = [%d, %d], want a %v lookback from now and an end not before now", from, to, targetsLookback)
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
	// carol's page has not arrived: nothing may be saved yet, or a drop now
	// would leave her conversation outside every later window.
	if v, _ := sh.h.store.Setting(sh.ctx, targetsSettingKey("libera")); v != "" {
		t.Fatalf("watermark saved while a discovery is still in flight: %q", v)
	}
	if m, _ := sh.h.store.Latest(sh.ctx, "libera", "AlteredParadox", 5); len(m) != 0 {
		t.Fatalf("a stray line in the targets batch was persisted: %+v", m)
	}

	// The LATEST reply creates the query buffer, stays unread, and
	// completes the round.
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
	carolAt := time.Date(2026, 7, 15, 0, 0, 4, 0, time.UTC).UnixMilli()
	if v, _ := sh.h.store.Setting(sh.ctx, targetsSettingKey("libera")); v != strconv.FormatInt(carolAt, 10) {
		t.Fatalf("watermark = %q, want the newest target time %d", v, carolAt)
	}

	// The next registration's window starts one millisecond below the
	// watermark: the bounds are exclusive, and a target sharing the
	// watermark's millisecond must not be skipped (see
	// TestTargetsTieAcrossAPageBoundary).
	sh.conn.ch <- irc.Event{Network: "libera", Kind: irc.EventState, State: irc.StateConnecting}
	sh.register()
	got = sh.other(3, "second registration")
	if f2 := strings.Fields(got[2]); f2[1] != strconv.FormatInt(carolAt-1, 10) {
		t.Fatalf("second window starts at %s, want just below the watermark %d", f2[1], carolAt)
	}
}

// The watermark never passes a conversation that was not fetched: a
// discovery that cannot be queued holds it just below that target, and a
// connection lost before a discovery's page arrives saves nothing at all —
// either way the next registration still has that conversation in its window.
func TestTargetsWatermarkWaitsForUnfetchedConversations(t *testing.T) {
	watermark := func(sh *syncHarness) string {
		v, _ := sh.h.store.Setting(sh.ctx, targetsSettingKey("libera"))
		return v
	}
	at := func(sec int) string {
		return strconv.FormatInt(time.Date(2026, 7, 15, 0, 0, sec, 0, time.UTC).UnixMilli(), 10)
	}

	// LATEST for dave cannot be queued (order in the reply does not matter).
	sh := newSyncHarness(t)
	sh.conn.pageSize = 100 // these replies are short pages: no further TARGETS (see TestTargetsPagesAreFollowed)
	sh.register()
	sh.other(1, "registration")
	sh.conn.mu.Lock()
	sh.conn.histRefuse = true
	sh.conn.mu.Unlock()
	sh.feed(
		":srv BATCH +t1 draft/chathistory-targets",
		"@batch=t1 :srv CHATHISTORY TARGETS #late 2026-07-15T00:00:09.000Z",
		"@batch=t1 :srv CHATHISTORY TARGETS dave 2026-07-15T00:00:05.000Z",
		"@batch=t1 :srv CHATHISTORY TARGETS #early 2026-07-15T00:00:02.000Z",
		":srv BATCH -t1",
	)
	sh.other(2, "refused discovery")
	want := strconv.FormatInt(time.Date(2026, 7, 15, 0, 0, 5, 0, time.UTC).UnixMilli()-1, 10)
	deadline := time.Now().Add(5 * time.Second)
	for watermark(sh) != want && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := watermark(sh); got != want {
		t.Fatalf("watermark = %q, want %s: just below dave (%s), although #late is newer", got, want, at(5))
	}

	// The connection drops with erin's page still outstanding.
	sh = newSyncHarness(t)
	sh.register()
	sh.other(1, "registration")
	sh.feed(
		":srv BATCH +t1 draft/chathistory-targets",
		"@batch=t1 :srv CHATHISTORY TARGETS erin 2026-07-15T00:00:05.000Z",
		":srv BATCH -t1",
	)
	sh.other(2, "discovery sent")
	sh.conn.ch <- irc.Event{Network: "libera", Kind: irc.EventState, State: irc.StateConnecting}
	sh.register()
	sh.other(3, "re-registration")
	if got := watermark(sh); got != "" {
		t.Fatalf("watermark = %q after a drop mid-discovery, want none saved", got)
	}
	// A refused discovery (FAIL) does not hold the watermark back for good.
	sh.feed(
		":srv BATCH +t2 draft/chathistory-targets",
		"@batch=t2 :srv CHATHISTORY TARGETS erin 2026-07-15T00:00:05.000Z",
		":srv BATCH -t2",
	)
	sh.other(4, "second discovery")
	sh.feed(":srv FAIL CHATHISTORY INVALID_TARGET LATEST erin :Messages could not be retrieved")
	for watermark(sh) != at(5) && time.Now().Before(deadline.Add(5*time.Second)) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := watermark(sh); got != at(5) {
		t.Fatalf("watermark = %q after the discovery was refused, want %s", got, at(5))
	}
}

// Closing a query with purge must not have the next TARGETS reply re-open
// it — unless something was said after the purge. That is a cutoff for the
// ONE conversation: it must not move the network-wide watermark, which
// would skip unrelated conversations still waiting to be fetched.
func TestPurgedQueryIsNotRediscovered(t *testing.T) {
	sh := newSyncHarness(t)
	sh.conn.pageSize = 100 // these replies are short pages: no further TARGETS (see TestTargetsPagesAreFollowed)
	lastAt := time.Date(2026, 7, 15, 0, 0, 30, 0, time.UTC)
	sh.seed("Frank", "f1", lastAt.UnixMilli())
	purge := true
	sh.s.Handle(sh.ctx, request(t, "close_buffer", 1, BufferRef{Network: "libera", Buffer: "Frank", Purge: &purge}))
	recv(t, sh.s, "ok", "buffer_closed")
	if v, _ := sh.h.store.Setting(sh.ctx, targetsSettingKey("libera")); v != "" {
		t.Fatalf("a purge moved the network watermark to %q; it must only record a cutoff for that query", v)
	}

	sh.register()
	sh.other(1, "registration")
	stamp := func(d time.Duration) string { return lastAt.Add(d).Format("2006-01-02T15:04:05.000Z") }
	// The server lists the purged conversation at its old last message, and
	// an older conversation (dave) whose fetch cannot be queued.
	sh.conn.mu.Lock()
	sh.conn.histRefuse = true
	sh.conn.mu.Unlock()
	sh.feed(
		":srv BATCH +t1 draft/chathistory-targets",
		"@batch=t1 :srv CHATHISTORY TARGETS frank "+stamp(0),
		"@batch=t1 :srv CHATHISTORY TARGETS dave "+stamp(-10*time.Second),
		":srv BATCH -t1",
	)
	got := sh.other(2, "targets reply")
	if got[1] != "LATEST dave" {
		t.Fatalf("requests = %v: the purged conversation must not be fetched, dave must be tried", got)
	}
	want := strconv.FormatInt(lastAt.Add(-10*time.Second).UnixMilli()-1, 10)
	deadline := time.Now().Add(5 * time.Second)
	watermark := func() string {
		v, _ := sh.h.store.Setting(sh.ctx, targetsSettingKey("libera"))
		return v
	}
	for watermark() != want && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := watermark(); got != want {
		t.Fatalf("watermark = %q, want %s: below the unfetched dave, though the purged frank is newer", got, want)
	}

	// Next round: frank has said something since the purge — he is back.
	// (The close grace that keeps stragglers from re-creating a buffer just
	// closed has long passed by then; here the test has to say so.)
	sh.h.mu.Lock()
	clear(sh.h.recentClose)
	sh.h.mu.Unlock()
	sh.conn.mu.Lock()
	sh.conn.histRefuse = false
	sh.conn.mu.Unlock()
	sh.conn.ch <- irc.Event{Network: "libera", Kind: irc.EventState, State: irc.StateConnecting}
	sh.register()
	sh.other(3, "second registration")
	sh.feed(
		":srv BATCH +t2 draft/chathistory-targets",
		"@batch=t2 :srv CHATHISTORY TARGETS frank "+stamp(time.Minute),
		":srv BATCH -t2",
	)
	// Only what was said AFTER the purge is asked for: an unqualified LATEST
	// would bring the purged messages back with the new one.
	sh.other(3, "second targets reply: no LATEST for a purged conversation")
	wantReq := fmt.Sprintf("frank@%d@", lastAt.UnixMilli())
	deadline = time.Now().Add(5 * time.Second)
	for !slices.Contains(sh.conn.histReqs(), wantReq) && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := sh.conn.histReqs(); !slices.Contains(got, wantReq) {
		t.Fatalf("AFTER requests = %v, want %q: the reopened conversation from its purge cutoff", got, wantReq)
	}
	// Its reply resolves the discovery and is paged forward like a resume.
	sh.feed(
		":srv BATCH +r1 chathistory frank",
		"@batch=r1;msgid=f2;time="+stamp(time.Minute)+" :frank!u@h PRIVMSG AlteredParadox :are you there?",
		":srv BATCH -r1",
	)
	wantNext := fmt.Sprintf("frank@%d@f2", lastAt.Add(time.Minute).UnixMilli())
	deadline = time.Now().Add(5 * time.Second)
	for !slices.Contains(sh.conn.histReqs(), wantNext) && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := sh.conn.histReqs(); !slices.Contains(got, wantNext) {
		t.Fatalf("AFTER requests = %v, want the follow-up %q", got, wantNext)
	}
	if msgs, err := sh.h.store.Latest(sh.ctx, "libera", "frank", 10); err != nil || len(msgs) != 1 || msgs[0].MsgID != "f2" {
		t.Fatalf("frank after the reopen: %+v (err %v), want only the message from after the purge", msgs, err)
	}

	// A channel close, or an archive, records nothing.
	sh2 := newSyncHarness(t)
	sh2.seed("#chan", "c1", lastAt.UnixMilli())
	sh2.seed("gina", "g1", lastAt.UnixMilli())
	keep := false
	sh2.s.Handle(sh2.ctx, request(t, "close_buffer", 1, BufferRef{Network: "libera", Buffer: "#chan", Purge: &purge}))
	recv(t, sh2.s, "ok", "buffer_closed")
	sh2.s.Handle(sh2.ctx, request(t, "close_buffer", 2, BufferRef{Network: "libera", Buffer: "gina", Purge: &keep}))
	recv(t, sh2.s, "ok", "buffer_closed")
	if v, _ := sh2.h.store.Setting(sh2.ctx, purgedSettingKey("libera")); v != "" {
		t.Fatalf("purge cutoffs = %q after closing a channel and archiving a query, want none", v)
	}
}

// A retrieval error is not a completed discovery: after "FAIL CHATHISTORY
// MESSAGE_ERROR" the conversation was never retained, so the watermark must
// stay below it (INVALID_TARGET, by contrast, is final). On a network with
// draft/read-marker a discovered conversation also has its shared read
// position requested, since backfill ran before its buffer existed.
func TestDiscoveryErrorsAndMarkers(t *testing.T) {
	sh := newSyncHarness(t)
	sh.conn.caps["draft/read-marker"] = true
	sh.register()
	sh.other(1, "registration")
	sh.feed(
		":srv BATCH +t1 draft/chathistory-targets",
		"@batch=t1 :srv CHATHISTORY TARGETS #seen 2026-07-15T00:00:01.000Z",
		"@batch=t1 :srv CHATHISTORY TARGETS erin 2026-07-15T00:00:05.000Z",
		"@batch=t1 :srv CHATHISTORY TARGETS hank 2026-07-15T00:00:09.000Z",
		":srv BATCH -t1",
	)
	sh.other(3, "two discoveries")
	sh.feed(":srv FAIL CHATHISTORY MESSAGE_ERROR LATEST erin :Messages could not be retrieved")
	sh.feed(
		":srv BATCH +l1 chathistory hank",
		"@batch=l1;msgid=h1;time=2026-07-15T00:00:09.000Z :hank!u@h PRIVMSG AlteredParadox :hi",
		":srv BATCH -l1",
	)
	want := strconv.FormatInt(time.Date(2026, 7, 15, 0, 0, 5, 0, time.UTC).UnixMilli()-1, 10)
	deadline := time.Now().Add(5 * time.Second)
	watermark := func() string {
		v, _ := sh.h.store.Setting(sh.ctx, targetsSettingKey("libera"))
		return v
	}
	for watermark() != want && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := watermark(); got != want {
		t.Fatalf("watermark = %q, want %s: below erin, whose page failed to be retrieved", got, want)
	}
	marked := func() (marks []string) {
		for _, m := range sh.conn.sentMsgs() {
			if m.Command == "MARKREAD" {
				marks = append(marks, m.Param(0))
			}
		}
		return marks
	}
	for len(marked()) == 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond) // a surplus request would land here
	marks := marked()
	if len(marks) != 1 || marks[0] != "hank" {
		t.Fatalf("MARKREAD requests = %v, want one for the discovered hank only (erin's page failed: no buffer)", marks)
	}
}

// Requests are issued from the hub loop and from sessions at once; the
// per-target FIFO of kinds must nevertheless be in the order the requests
// reached the wire, or replies would be finished as the wrong kind.
func TestHistoryRequestOrderMatchesWireOrder(t *testing.T) {
	sh := newSyncHarness(t)
	// The AFTER sender is slow between being recorded and reaching the wire
	// — the window in which, unserialized, the LATEST sender overtakes it.
	sh.conn.afterDelay = 2 * time.Millisecond
	recorded := func() int {
		sh.h.mu.Lock()
		defer sh.h.mu.Unlock()
		hs := sh.h.histSync["libera"]
		if hs == nil {
			return 0
		}
		return len(hs.pending["#go"])
	}
	kindOf := map[string]histKind{"AFTER #go": histAfter, "LATEST #go": histLatest}
	for round := 0; round < 20; round++ {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); sh.h.requestAfter(sh.conn, "#go", irc.HistoryAnchor{Ms: 1000}) }()
		// Let the AFTER get recorded (it is now dawdling before its send),
		// then issue the LATEST.
		for recorded() == 0 {
			time.Sleep(50 * time.Microsecond)
		}
		go func() { defer wg.Done(); sh.h.requestLatest(sh.conn, "#go") }()
		wg.Wait()

		wire := sh.conn.histWireOrder()
		wire = wire[len(wire)-2:]
		for i, sent := range wire {
			if got := sh.h.claimHistory("libera", "#go"); got != kindOf[sent] {
				t.Fatalf("round %d: reply %d would be finished as kind %d, but the request on the wire was %q", round, i, got, sent)
			}
		}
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

// A BEFORE the server never answers must not leave "load older history"
// acknowledged but dead until the next reconnect: once beforeBusyTTL has
// passed, the next request goes out again (and the stale one is no longer
// waited for).
func TestFetchOlderRetriesAfterAnUnansweredRequest(t *testing.T) {
	sh := newSyncHarness(t)
	sh.seed("#go", "old", 5000)
	sh.s.Handle(sh.ctx, request(t, "fetch_older", 1, FetchOlderReq{Network: "libera", Buffer: "#go"}))
	recv(t, sh.s, "ok")
	sh.other(1, "first fetch_older")

	// Inside the TTL a repeat is acknowledged without sending.
	sh.s.Handle(sh.ctx, request(t, "fetch_older", 2, FetchOlderReq{Network: "libera", Buffer: "#go"}))
	recv(t, sh.s, "ok")
	sh.other(1, "repeat inside the TTL")

	// No reply ever comes; the TTL passes.
	sh.h.mu.Lock()
	sh.h.histStateLocked("libera").beforeBusy["#go"] = time.Now().Add(-beforeBusyTTL - time.Second)
	sh.h.mu.Unlock()
	if more, pending := sh.h.upstreamOlder("libera", "#go"); !more || pending {
		t.Fatalf("after the TTL: more=%v pending=%v, want the offer back and nothing pending", more, pending)
	}
	sh.s.Handle(sh.ctx, request(t, "fetch_older", 3, FetchOlderReq{Network: "libera", Buffer: "#go"}))
	recv(t, sh.s, "ok")
	sh.other(2, "retry after the TTL")

	// Both requests keep their place. With a resume queued behind them, the
	// two BEFORE replies are each read as a BEFORE and the third reply as
	// the resume — the second BEFORE reply must not be taken for it.
	sh.h.requestAfter(sh.conn, "#go", irc.HistoryAnchor{Ms: 5000, MsgID: "old"})
	older := func(ref, id string, ms int) {
		t.Helper()
		sh.feed(
			":srv BATCH +"+ref+" chathistory #go",
			fmt.Sprintf("@batch=%s;msgid=%s;time=1970-01-01T00:00:0%d.000Z :bob!u@h PRIVMSG #go :older", ref, id, ms),
			":srv BATCH -"+ref,
		)
		if got := decode[HistoryOlderData](t, recv(t, sh.s, "history_older")); got.Count != 1 {
			t.Fatalf("reply %s: history_older = %+v", ref, got)
		}
	}
	older("b0", "o0", 1)
	older("b1", "o1", 2)
	sh.feed(
		":srv BATCH +a1 chathistory #go",
		"@batch=a1;msgid=n1;time=1970-01-01T00:00:09.000Z :bob!u@h PRIVMSG #go :newer",
		":srv BATCH -a1",
	)
	recv(t, sh.s, "history_changed") // the resume page: announced as a change, not as older history
}

// A request whose reply never comes gives up its place after histReplyTTL,
// so one lost reply does not shift every later reply for the target onto
// the wrong request. And a batch nothing is waiting for is stored and
// announced but never paged on from: it may be an OLD page (that lost
// reply, late), and an AFTER from its last message would re-walk history
// we hold and spend the target's page budget.
func TestLostHistoryReplyGivesUpItsPlace(t *testing.T) {
	sh := newSyncHarness(t)
	sh.seed("#go", "old", 5000)
	sh.s.Handle(sh.ctx, request(t, "fetch_older", 1, FetchOlderReq{Network: "libera", Buffer: "#go"}))
	recv(t, sh.s, "ok")
	sh.other(1, "fetch_older")
	// No reply; long enough to be presumed lost.
	sh.h.mu.Lock()
	sh.h.histStateLocked("libera").pending["#go"][0].at = time.Now().Add(-histReplyTTL - time.Second)
	sh.h.mu.Unlock()

	// A resume sent now is answered as a resume.
	sh.h.requestAfter(sh.conn, "#go", irc.HistoryAnchor{Ms: 5000, MsgID: "old"})
	sh.feed(
		":srv BATCH +a1 chathistory #go",
		":srv BATCH -a1", // empty: nothing newer, no follow-up
	)
	recv(t, sh.s, "history_changed")
	if got := sh.h.claimHistory("libera", "#go"); got != histUnasked {
		t.Fatalf("request kind %d is still queued", got)
	}

	// The lost reply turns up after all.
	sh.conn.mu.Lock()
	asked := len(sh.conn.hist) + len(sh.conn.histOther)
	sh.conn.mu.Unlock()
	sh.feed(
		":srv BATCH +b0 chathistory #go",
		"@batch=b0;msgid=o0;time=1970-01-01T00:00:00.500Z :bob!u@h PRIVMSG #go :older still",
		":srv BATCH -b0",
	)
	recv(t, sh.s, "history_changed")
	time.Sleep(20 * time.Millisecond) // a follow-up request would land here
	sh.conn.mu.Lock()
	now := len(sh.conn.hist) + len(sh.conn.histOther)
	sh.conn.mu.Unlock()
	if now != asked {
		t.Fatalf("an unasked-for page triggered %d more history request(s): %v %v", now-asked, sh.conn.hist, sh.conn.histOther)
	}
}

// A retrieval error on a BEFORE is not "nothing older": the offer stays.
func TestFetchOlderRetrievalErrorIsRetryable(t *testing.T) {
	sh := newSyncHarness(t)
	sh.seed("#go", "old", 5000)
	sh.s.Handle(sh.ctx, request(t, "fetch_older", 1, FetchOlderReq{Network: "libera", Buffer: "#go"}))
	recv(t, sh.s, "ok")
	sh.feed(":srv FAIL CHATHISTORY MESSAGE_ERROR BEFORE #go :Messages could not be retrieved")
	if older := decode[HistoryOlderData](t, recv(t, sh.s, "history_older", "server_info")); older.Count != 0 || !older.More {
		t.Fatalf("history_older = %+v, want nothing fetched and the offer still open", older)
	}
	if more, pending := sh.h.upstreamOlder("libera", "#go"); !more || pending {
		t.Fatalf("after a retrieval error: more=%v pending=%v, want the offer intact", more, pending)
	}
	sh.s.Handle(sh.ctx, request(t, "fetch_older", 2, FetchOlderReq{Network: "libera", Buffer: "#go"}))
	recv(t, sh.s, "ok", "server_info")
	sh.other(2, "second attempt goes out")
}

// A purge cutoff outlives the discovery watermark passing it: the watermark
// only filters TARGETS entries, and when the correspondent writes again the
// conversation must still be re-opened from the cutoff, not with LATEST.
func TestPurgeCutoffOutlivesTheWatermark(t *testing.T) {
	sh := newSyncHarness(t)
	lastAt := time.Date(2026, 7, 15, 0, 0, 30, 0, time.UTC)
	sh.seed("Frank", "f1", lastAt.UnixMilli())
	purge := true
	sh.s.Handle(sh.ctx, request(t, "close_buffer", 1, BufferRef{Network: "libera", Buffer: "Frank", Purge: &purge}))
	recv(t, sh.s, "ok", "buffer_closed")
	stamp := func(d time.Duration) string { return lastAt.Add(d).Format("2006-01-02T15:04:05.000Z") }

	// Round one: frank is listed with nothing new; the watermark moves to
	// (and past) his cutoff.
	sh.register()
	sh.other(1, "registration")
	sh.feed(
		":srv BATCH +t1 draft/chathistory-targets",
		"@batch=t1 :srv CHATHISTORY TARGETS frank "+stamp(0),
		":srv BATCH -t1",
	)
	want := strconv.FormatInt(lastAt.UnixMilli(), 10)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if v, _ := sh.h.store.Setting(sh.ctx, targetsSettingKey("libera")); v == want {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if v, _ := sh.h.store.Setting(sh.ctx, purgedSettingKey("libera")); !strings.Contains(v, "frank") {
		t.Fatalf("purge cutoffs = %q after the watermark passed frank's: the cutoff was dropped", v)
	}

	// Round two, later: frank has written. Still AFTER the cutoff, no LATEST.
	sh.h.mu.Lock()
	clear(sh.h.recentClose)
	sh.h.mu.Unlock()
	sh.conn.ch <- irc.Event{Network: "libera", Kind: irc.EventState, State: irc.StateConnecting}
	sh.register()
	sh.other(2, "second registration")
	sh.feed(
		":srv BATCH +t2 draft/chathistory-targets",
		"@batch=t2 :srv CHATHISTORY TARGETS frank "+stamp(time.Hour),
		":srv BATCH -t2",
	)
	wantReq := fmt.Sprintf("frank@%d@", lastAt.UnixMilli())
	deadline = time.Now().Add(5 * time.Second)
	for !slices.Contains(sh.conn.histReqs(), wantReq) && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := sh.conn.histReqs(); !slices.Contains(got, wantReq) {
		t.Fatalf("AFTER requests = %v, want %q", got, wantReq)
	}
	sh.other(2, "no LATEST for the purged conversation")
}

// A FAIL names the subcommand it answers and is matched to a request of
// that kind: with an unanswered BEFORE still queued, a failed AFTER must
// not finish the BEFORE (and stay pending itself).
func TestHistoryFailureIsMatchedBySubcommand(t *testing.T) {
	sh := newSyncHarness(t)
	sh.seed("#go", "old", 5000)
	sh.s.Handle(sh.ctx, request(t, "fetch_older", 1, FetchOlderReq{Network: "libera", Buffer: "#go"}))
	recv(t, sh.s, "ok")
	sh.other(1, "fetch_older")
	sh.h.requestAfter(sh.conn, "#go", irc.HistoryAnchor{Ms: 5000, MsgID: "old"})

	sh.feed(":srv FAIL CHATHISTORY MESSAGE_ERROR AFTER #go :Messages could not be retrieved")
	recv(t, sh.s, "server_info")
	expectSilence(t, sh.s) // no history_older: the BEFORE is still waiting
	if more, pending := sh.h.upstreamOlder("libera", "#go"); !more || !pending {
		t.Fatalf("after a failed AFTER: more=%v pending=%v, want the BEFORE still in flight", more, pending)
	}
	// The BEFORE's own reply is then read as a BEFORE.
	sh.feed(
		":srv BATCH +b1 chathistory #go",
		"@batch=b1;msgid=o1;time=1970-01-01T00:00:01.000Z :bob!u@h PRIVMSG #go :older",
		":srv BATCH -b1",
	)
	if older := decode[HistoryOlderData](t, recv(t, sh.s, "history_older")); older.Count != 1 {
		t.Fatalf("history_older = %+v", older)
	}
	// A failure for a kind nothing is waiting for changes nothing.
	sh.feed(":srv FAIL CHATHISTORY MESSAGE_ERROR LATEST #go :Messages could not be retrieved")
	recv(t, sh.s, "server_info")
	expectSilence(t, sh.s)
}

// A REDACT replayed in an older-history page can scrub a row of the server
// buffer; clients with the lobby loaded must be told, although the page
// itself is announced as history_older for its own buffer only.
func TestOlderHistoryPageInvalidatesTheLobby(t *testing.T) {
	sh := newSyncHarness(t)
	sh.seed("carol", "c9", 9000)
	// A private NOTICE from carol sits in the server buffer.
	if _, err := sh.h.store.Append(sh.ctx, "libera", serverBufferTarget, store.Message{
		Time: time.UnixMilli(100), MsgID: "n1", Sender: "carol", Command: "NOTICE", Raw: ":carol!c@h NOTICE AlteredParadox :psst",
	}); err != nil {
		t.Fatal(err)
	}
	sh.s.Handle(sh.ctx, request(t, "fetch_older", 1, FetchOlderReq{Network: "libera", Buffer: "carol"}))
	recv(t, sh.s, "ok")
	sh.feed(
		":srv BATCH +b1 chathistory carol",
		"@batch=b1;time=1970-01-01T00:00:01.000Z :carol!c@h REDACT AlteredParadox n1 :oops",
		":srv BATCH -b1",
	)
	if got := decode[HistoryChangedData](t, recv(t, sh.s, "history_changed", "history_older")).Buffer; got != serverBufferTarget {
		t.Fatalf("history_changed for %q, want the server buffer whose row an older page scrubbed", got)
	}
}

// One TARGETS page is often not the whole window: channels and known
// conversations count toward its limit. A full page is followed by another
// request from the new watermark, so the stranger listed after a page of
// busy channels is still found on this connection — within a bound, and
// never when the watermark did not move.
func TestTargetsPagesAreFollowed(t *testing.T) {
	sh := newSyncHarness(t)
	sh.conn.pageSize = 2
	sh.register()
	sh.other(1, "registration")
	sh.feed(
		":srv BATCH +t1 draft/chathistory-targets",
		"@batch=t1 :srv CHATHISTORY TARGETS #one 2026-07-15T00:00:01.000Z",
		"@batch=t1 :srv CHATHISTORY TARGETS #two 2026-07-15T00:00:02.000Z",
		":srv BATCH -t1",
	)
	got := sh.other(2, "a full page is followed")
	if !strings.HasPrefix(got[1], "TARGETS ") {
		t.Fatalf("second request = %q, want another TARGETS", got[1])
	}
	// The next page holds the stranger; it is short, so paging ends there.
	sh.feed(
		":srv BATCH +t2 draft/chathistory-targets",
		"@batch=t2 :srv CHATHISTORY TARGETS stranger 2026-07-15T00:00:03.000Z",
		":srv BATCH -t2",
	)
	if got := sh.other(3, "the stranger on page two is fetched"); got[2] != "LATEST stranger" {
		t.Fatalf("third request = %q, want LATEST stranger", got[2])
	}
	sh.feed(":srv BATCH +l1 chathistory stranger", ":srv BATCH -l1")
	sh.other(3, "a short page ends the paging")

	// A full page that cannot move the watermark is not asked for again.
	sh2 := newSyncHarness(t)
	sh2.conn.pageSize = 2
	sh2.conn.mu.Lock()
	sh2.conn.histRefuse = false
	sh2.conn.mu.Unlock()
	sh2.register()
	sh2.other(1, "registration")
	sh2.feed(
		":srv BATCH +t1 draft/chathistory-targets",
		"@batch=t1 :srv CHATHISTORY TARGETS #one 2026-07-15T00:00:01.000Z",
		"@batch=t1 :srv CHATHISTORY TARGETS #two 2026-07-15T00:00:02.000Z",
		":srv BATCH -t1",
	)
	sh2.other(2, "first full page followed")
	sh2.feed( // the server returns the very same page again
		":srv BATCH +t2 draft/chathistory-targets",
		"@batch=t2 :srv CHATHISTORY TARGETS #one 2026-07-15T00:00:01.000Z",
		"@batch=t2 :srv CHATHISTORY TARGETS #two 2026-07-15T00:00:02.000Z",
		":srv BATCH -t2",
	)
	sh2.other(2, "no progress: not asked a third time")
}

// Two targets can share a millisecond across a TARGETS page boundary. The
// bounds are exclusive, so the next request starts one millisecond below
// the watermark: the boundary is listed again and the second target found.
func TestTargetsTieAcrossAPageBoundary(t *testing.T) {
	sh := newSyncHarness(t)
	sh.conn.pageSize = 2
	sh.register()
	sh.other(1, "registration")
	sh.feed(
		":srv BATCH +t1 draft/chathistory-targets",
		"@batch=t1 :srv CHATHISTORY TARGETS #one 2026-07-15T00:00:01.000Z",
		"@batch=t1 :srv CHATHISTORY TARGETS #two 2026-07-15T00:00:02.000Z",
		":srv BATCH -t1",
	)
	got := sh.other(2, "a full page is followed")
	boundary := time.Date(2026, 7, 15, 0, 0, 2, 0, time.UTC).UnixMilli()
	if want := fmt.Sprintf("TARGETS %d ", boundary-1); !strings.HasPrefix(got[1], want) {
		t.Fatalf("second request = %q, want it to start one millisecond below the boundary (%q…)", got[1], want)
	}
	// The stranger shares #two's millisecond and was cut off by the page.
	sh.feed(
		":srv BATCH +t2 draft/chathistory-targets",
		"@batch=t2 :srv CHATHISTORY TARGETS #two 2026-07-15T00:00:02.000Z",
		"@batch=t2 :srv CHATHISTORY TARGETS stranger 2026-07-15T00:00:02.000Z",
		":srv BATCH -t2",
	)
	if got := sh.other(3, "the tied target is fetched"); got[2] != "LATEST stranger" {
		t.Fatalf("third request = %q, want LATEST stranger", got[2])
	}
	sh.feed(":srv BATCH +l1 chathistory stranger", ":srv BATCH -l1")
	// A full page that moved nothing ends the round; the checkpoint stays.
	sh.other(3, "no progress on a full page: not asked again")
	if v, _ := sh.h.store.Setting(sh.ctx, targetsSettingKey("libera")); v != strconv.FormatInt(boundary, 10) {
		t.Fatalf("watermark = %q, want it kept at the boundary %d", v, boundary)
	}
}

// A reopen that stores nothing — an empty page here — does not use the
// purge cutoff up: the conversation is still gone, and the next time it is
// listed it must again be fetched from the cutoff, not with LATEST.
func TestEmptyReopenKeepsThePurgeCutoff(t *testing.T) {
	sh := newSyncHarness(t)
	sh.conn.pageSize = 100
	lastAt := time.Date(2026, 7, 15, 0, 0, 30, 0, time.UTC)
	sh.seed("Frank", "f1", lastAt.UnixMilli())
	purge := true
	sh.s.Handle(sh.ctx, request(t, "close_buffer", 1, BufferRef{Network: "libera", Buffer: "Frank", Purge: &purge}))
	recv(t, sh.s, "ok", "buffer_closed")
	sh.h.mu.Lock()
	clear(sh.h.recentClose)
	sh.h.mu.Unlock()
	stamp := func(d time.Duration) string { return lastAt.Add(d).Format("2006-01-02T15:04:05.000Z") }
	round := func(ref string, d time.Duration, n int) {
		t.Helper()
		sh.register()
		sh.feed(
			":srv BATCH +"+ref+" draft/chathistory-targets",
			"@batch="+ref+" :srv CHATHISTORY TARGETS frank "+stamp(d),
			":srv BATCH -"+ref,
		)
		want := fmt.Sprintf("frank@%d@", lastAt.UnixMilli())
		deadline := time.Now().Add(5 * time.Second)
		count := func() (c int) {
			for _, r := range sh.conn.histReqs() {
				if r == want {
					c++
				}
			}
			return c
		}
		for count() < n && time.Now().Before(deadline) {
			time.Sleep(2 * time.Millisecond)
		}
		if count() != n {
			t.Fatalf("round %s: AFTER-cutoff requests = %v, want %d of %q", ref, sh.conn.histReqs(), n, want)
		}
	}
	round("t1", time.Minute, 1)
	sh.feed(":srv BATCH +r1 chathistory frank", ":srv BATCH -r1") // the reopen comes back empty
	recv(t, sh.s, "history_changed", "buffer_closed", "ok", "state", "server_info")
	if v, _ := sh.h.store.Setting(sh.ctx, purgedSettingKey("libera")); !strings.Contains(v, "frank") {
		t.Fatalf("purge cutoffs = %q after an empty reopen: the cutoff was spent though nothing came back", v)
	}
	// Listed again on the next connection: from the cutoff again, never LATEST.
	sh.conn.ch <- irc.Event{Network: "libera", Kind: irc.EventState, State: irc.StateConnecting}
	round("t2", 2*time.Minute, 2)
	for _, r := range sh.conn.histOtherReqs() {
		if strings.HasPrefix(r, "LATEST frank") {
			t.Fatalf("requests = %v: the purged conversation was fetched with LATEST", sh.conn.histOtherReqs())
		}
	}
}

// A discovery whose page arrives but is not stored — here the buffer was
// closed a moment ago, so its replayed lines are dropped; a network at its
// buffer limit behaves the same — is not "fetched": the watermark stays
// below that conversation and a later connection asks again.
func TestUnstoredDiscoveryHoldsTheWatermark(t *testing.T) {
	sh := newSyncHarness(t)
	sh.conn.pageSize = 100
	sh.h.markClosed("libera", "dave", time.Now().UnixMilli()) // replayed lines for dave are dropped
	sh.register()
	sh.other(1, "registration")
	sh.feed(
		":srv BATCH +t1 draft/chathistory-targets",
		"@batch=t1 :srv CHATHISTORY TARGETS dave 2026-07-15T00:00:05.000Z",
		"@batch=t1 :srv CHATHISTORY TARGETS #seen 2026-07-15T00:00:09.000Z",
		":srv BATCH -t1",
	)
	sh.other(2, "dave's page is requested")
	sh.feed(
		":srv BATCH +l1 chathistory dave",
		"@batch=l1;msgid=d1;time=2026-07-15T00:00:05.000Z :dave!u@h PRIVMSG AlteredParadox :hello?",
		":srv BATCH -l1",
	)
	want := strconv.FormatInt(time.Date(2026, 7, 15, 0, 0, 5, 0, time.UTC).UnixMilli()-1, 10)
	deadline := time.Now().Add(5 * time.Second)
	watermark := func() string {
		v, _ := sh.h.store.Setting(sh.ctx, targetsSettingKey("libera"))
		return v
	}
	for watermark() != want && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := watermark(); got != want {
		t.Fatalf("watermark = %q, want %s: below dave, whose page was received but not stored", got, want)
	}
}

// History is not asked for under a name no buffer can have, and nothing is
// remembered about the request that was not made.
func TestNoHistoryRequestForAnOverlongName(t *testing.T) {
	sh := newSyncHarness(t)
	long := "#" + strings.Repeat("a", maxHistoryTargetBytes)
	sh.feed(":AlteredParadox!u@h JOIN "+long, ":AlteredParadox!u@h JOIN #new")
	if got := sh.other(1, "the join after it"); got[0] != "LATEST #new" {
		t.Fatalf("request = %q, want only LATEST #new", got[0])
	}
	sh.h.mu.Lock()
	pending := len(sh.h.histSync["libera"].pending)
	sh.h.mu.Unlock()
	if pending != 1 {
		t.Errorf("%d requests outstanding, want 1 (#new)", pending)
	}
}

// Stopping a network forgets its connection-scoped bookkeeping: a stopped
// network does not reconnect, which is the other time it is cleared.
func TestStopNetworkForgetsHistoryBookkeeping(t *testing.T) {
	sh := newSyncHarness(t)
	sh.feed(":AlteredParadox!u@h JOIN #new")
	sh.other(1, "first join")
	sh.h.StopNetwork("libera")
	sh.h.mu.Lock()
	_, kept := sh.h.histSync["libera"]
	sh.h.mu.Unlock()
	if kept {
		t.Error("history bookkeeping kept for a stopped network")
	}
}
