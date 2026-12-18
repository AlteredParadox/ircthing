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
	"ircthing/internal/store"

	ircv4 "gopkg.in/irc.v4"
)

// The server-time spec's own example is a leap second,
// "@time=2012-06-30T23:59:60.419Z". Go rejects second 60, which used to
// make the message fall back to its receipt time; it is now pinned to the
// last millisecond of :59 (see parseServerTime for why not forward).
func TestServerTimeLeapSecond(t *testing.T) {
	at := func(tag string) (time.Time, bool) {
		return serverTime(irc.Event{
			Network: "n", Kind: irc.EventMessage, Time: time.Now(),
			Msg: ircv4.MustParseMessage("@time=" + tag + " :a!u@h PRIVMSG #c :hi"),
		})
	}
	leap, ok := at("2012-06-30T23:59:60.419Z")
	want := time.Date(2012, 6, 30, 23, 59, 59, 999e6, time.UTC)
	if !ok || !leap.Equal(want) {
		t.Fatalf("leap second = %v (ok %v), want %v", leap, ok, want)
	}
	// It must sort — and, as an exclusive AFTER cursor, resume — before the
	// first real message of the next day, and not before the second it
	// follows.
	if next, ok := at("2012-07-01T00:00:00.100Z"); !ok || !next.After(leap) {
		t.Fatalf("first post-leap message %v does not sort after the leap second %v", next, leap)
	}
	if before, ok := at("2012-06-30T23:59:59.419Z"); !ok || before.After(leap) {
		t.Fatalf("a message from 23:59:59 (%v) sorts after the leap second %v", before, leap)
	}
	// Ordinary stamps are untouched; other out-of-range fields stay invalid.
	if got, ok := at("2012-06-30T23:59:59.419Z"); !ok || !got.Equal(time.Date(2012, 6, 30, 23, 59, 59, 419e6, time.UTC)) {
		t.Fatalf("ordinary stamp = %v (ok %v)", got, ok)
	}
	for _, bad := range []string{"2012-06-30T23:59:61.000Z", "2012-06-30T23:60:60.000Z", "2012-06-30T23:59:60", "garbage:60"} {
		if got, ok := at(bad); ok {
			t.Fatalf("%q accepted as %v", bad, got)
		}
	}
}

// leapPinned is where a message from the leap second of 2016-12-31 is
// stored: the last millisecond before it.
var leapPinned = time.Date(2016, 12, 31, 23, 59, 59, 999_000_000, time.UTC)

// A stored message is turned back into a point to page from. One from a
// leap second carries the leap second's own milliseconds — taken from the
// stored line's tag, and only when that tag is where the stored time came
// from. Everything else is exactly the time and msgid it always was.
func TestStoredAnchor(t *testing.T) {
	ordinary := time.Date(2026, 7, 15, 12, 0, 0, 250_000_000, time.UTC)
	for _, tc := range []struct {
		name string
		msg  store.Message
		want irc.HistoryAnchor
	}{
		{"ordinary", store.Message{Time: ordinary, MsgID: "m1", Raw: "@msgid=m1;time=2026-07-15T12:00:00.250Z :bob!u@h PRIVMSG #go :hi"},
			irc.HistoryAnchor{Ms: ordinary.UnixMilli(), MsgID: "m1"}},
		{"leap second, no msgid", store.Message{Time: leapPinned, Raw: "@time=2016-12-31T23:59:60.419Z :bob!u@h PRIVMSG #go :hi"},
			irc.HistoryAnchor{Ms: leapPinned.UnixMilli(), Leap: true, LeapMilli: 419}},
		{"leap second with a msgid", store.Message{Time: leapPinned, MsgID: "m2", Raw: "@msgid=m2;time=2016-12-31T23:59:60Z :bob!u@h PRIVMSG #go :hi"},
			irc.HistoryAnchor{Ms: leapPinned.UnixMilli(), MsgID: "m2", Leap: true, LeapMilli: 0}},
		{"leap tag that was distrusted: stored under its receipt time", store.Message{Time: ordinary, Raw: "@time=2016-12-31T23:59:60.419Z :bob!u@h PRIVMSG #go :hi"},
			irc.HistoryAnchor{Ms: ordinary.UnixMilli()}},
		{"':60' in the text only", store.Message{Time: ordinary, Raw: "@time=2026-07-15T12:00:00.250Z :bob!u@h PRIVMSG #go :see you at 11:60"},
			irc.HistoryAnchor{Ms: ordinary.UnixMilli()}},
		{"a line that does not parse", store.Message{Time: leapPinned, Raw: "@time=2016-12-31T23:59:60.419Z"},
			irc.HistoryAnchor{Ms: leapPinned.UnixMilli()}},
		{"a line with no command", store.Message{Time: leapPinned, Raw: "@time=2016-12-31T23:59:60.419Z "},
			irc.HistoryAnchor{Ms: leapPinned.UnixMilli()}},
	} {
		if got := storedAnchor(tc.msg); got != tc.want {
			t.Errorf("%s: anchor = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// A full page of messages from one leap second, none with a msgid: the next
// page is asked for from the LAST line's own time. Asked from the stored
// time — the millisecond before the leap second — the server would send the
// same page again, every time, and the repeats would be stored as new.
func TestPagingPastALeapSecond(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{
		ch: make(chan irc.Event, 16), name: "libera", nick: "AlteredParadox", pageSize: 2,
		chans: map[string][]irc.Member{"#go": {{Nick: "AlteredParadox"}}},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	h.expectHistory("libera", "#go", histAfter)
	for _, line := range []string{
		":srv BATCH +h1 chathistory #go",
		"@batch=h1;time=2016-12-31T23:59:60.100Z :bob!u@h PRIVMSG #go :one",
		"@batch=h1;time=2016-12-31T23:59:60.700Z :bob!u@h PRIVMSG #go :two",
		":srv BATCH -h1",
	} {
		conn.ch <- irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(conn.histReqs()) == 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	want := fmt.Sprintf("#go@%d@@leap.700", leapPinned.UnixMilli())
	if got := conn.histReqs(); len(got) != 1 || got[0] != want {
		t.Fatalf("next page requested from %v, want %q", got, want)
	}
}

// Resuming on JOIN from a newest stored message that is from a leap second
// names the leap second too — with or without a msgid (which the
// connection prefers when the server takes msgids).
func TestJoinResumesFromAStoredLeapSecond(t *testing.T) {
	for _, msgid := range []string{"", "m9"} {
		h := newTestHub(t)
		ctx := context.Background()
		raw := "@time=2016-12-31T23:59:60.419Z :bob!u@h PRIVMSG #go :the last thing said"
		if _, err := h.store.Append(ctx, "libera", "#go", store.Message{Time: leapPinned, MsgID: msgid, Sender: "bob", Command: "PRIVMSG", Raw: raw}); err != nil {
			t.Fatal(err)
		}
		c := &fakeConn{name: "libera", nick: "AlteredParadox", caps: map[string]bool{"draft/chathistory": true}}
		h.liveHints(ctx, c, irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(":AlteredParadox!u@h JOIN #go"), Time: time.Now()})
		want := fmt.Sprintf("#go@%d@%s@leap.419", leapPinned.UnixMilli(), msgid)
		if got := c.histReqs(); len(got) != 1 || got[0] != want {
			t.Fatalf("msgid %q: resume requested from %v, want %q", msgid, got, want)
		}
	}
}

// The order of lines within a batch is the server's choice. The msgid to
// page on from is the last line delivered — msgid paging follows the
// server's own order — and the time is that of the newest line, whichever
// line that was. Inside a leap second the leap second's own milliseconds
// decide; equal times keep the later-delivered line.
func TestBatchAnchorIsTheNewestLine(t *testing.T) {
	line := func(tags, text string) irc.Event {
		return irc.Event{Kind: irc.EventMessage, Msg: ircv4.MustParseMessage("@" + tags + " :bob!u@h PRIVMSG #go :" + text), Time: time.Now()}
	}
	at := func(s string) int64 {
		tm, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			t.Fatal(err)
		}
		return tm.UnixMilli()
	}
	for _, tc := range []struct {
		name  string
		lines []irc.Event
		want  irc.HistoryAnchor
	}{
		{"ascending, as servers send it", []irc.Event{
			line("msgid=a;time=2026-07-15T12:00:01.000Z", "one"), line("msgid=b;time=2026-07-15T12:00:02.000Z", "two"),
		}, irc.HistoryAnchor{Ms: at("2026-07-15T12:00:02Z"), MsgID: "b"}},
		{"newest delivered first", []irc.Event{
			line("msgid=b;time=2026-07-15T12:00:02.000Z", "two"), line("msgid=a;time=2026-07-15T12:00:01.000Z", "one"),
		}, irc.HistoryAnchor{Ms: at("2026-07-15T12:00:02Z"), MsgID: "a"}},
		{"server order with a slightly older time on the last line", []irc.Event{
			line("msgid=a;time=2026-07-15T12:00:01.000Z", "one"), line("msgid=b;time=2026-07-15T12:00:01.500Z", "two"),
			line("msgid=c;time=2026-07-15T12:00:01.400Z", "three"),
		}, irc.HistoryAnchor{Ms: at("2026-07-15T12:00:01.5Z"), MsgID: "c"}},
		{"last line has no msgid", []irc.Event{
			line("msgid=a;time=2026-07-15T12:00:01.000Z", "one"), line("time=2026-07-15T12:00:02.000Z", "two"),
		}, irc.HistoryAnchor{Ms: at("2026-07-15T12:00:02Z")}},
		{"equal times: the later line", []irc.Event{
			line("msgid=a;time=2026-07-15T12:00:01.000Z", "one"), line("msgid=b;time=2026-07-15T12:00:01.000Z", "two"),
		}, irc.HistoryAnchor{Ms: at("2026-07-15T12:00:01Z"), MsgID: "b"}},
		{"leap second, larger fraction delivered first", []irc.Event{
			line("time=2016-12-31T23:59:60.700Z", "two"), line("time=2016-12-31T23:59:60.100Z", "one"),
		}, irc.HistoryAnchor{Ms: leapPinned.UnixMilli(), Leap: true, LeapMilli: 700}},
		{"leap second after the ordinary last millisecond", []irc.Event{
			line("time=2016-12-31T23:59:60.000Z", "leap"), line("time=2016-12-31T23:59:59.999Z", "ordinary"),
		}, irc.HistoryAnchor{Ms: leapPinned.UnixMilli(), Leap: true, LeapMilli: 0}},
		{"past the leap second", []irc.Event{
			line("time=2016-12-31T23:59:60.700Z", "leap"), line("msgid=n;time=2017-01-01T00:00:00.000Z", "new year"),
		}, irc.HistoryAnchor{Ms: at("2017-01-01T00:00:00Z"), MsgID: "n"}},
	} {
		b := &histBatch{}
		for _, ev := range tc.lines {
			b.noteReplayed(ev)
		}
		if got := b.anchor(); got != tc.want || b.count != len(tc.lines) {
			t.Errorf("%s: anchor = %+v (count %d), want %+v", tc.name, got, b.count, tc.want)
		}
	}
}
