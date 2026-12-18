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
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	ircv4 "gopkg.in/irc.v4"
)

func metaOf(t *testing.T, r *roster, channel, nick string) (display, avatar string) {
	t.Helper()
	_, ms, ok := r.channel(channel)
	if !ok {
		t.Fatalf("channel %s not tracked", channel)
	}
	for _, m := range ms {
		if m.Nick == nick {
			return m.DisplayName, m.Avatar
		}
	}
	t.Fatalf("%s is not in %s", nick, channel)
	return "", ""
}

// METADATA for the two keys we show lands on the member, once per user and
// visible in every channel we share; other keys, channel targets and people
// we cannot see are ignored; an empty value unsets.
func TestRosterMetadata(t *testing.T) {
	r := testRoster()
	feed(t, r,
		joinGo,
		":srv 353 AlteredParadox = #go :@alice bob AlteredParadox",
		":srv 366 AlteredParadox #go :end",
		":AlteredParadox!u@h JOIN #rust",
		":srv 353 AlteredParadox = #rust :alice AlteredParadox",
		":srv 366 AlteredParadox #rust :end",
		":srv METADATA Alice display-name * :Alice Liddell",
		":srv METADATA alice avatar * :https://example.org/a/{size}.png",
		":srv METADATA alice pronouns * :she/her",                // not a key we show
		":srv METADATA #go display-name * :The Go Channel",       // a channel target
		":srv METADATA stranger display-name * :Nobody We Know",  // shares no channel with us
		":srv METADATA bob display-name * :\x0304Red\x03 Bob",    // formatting: refused
		":srv METADATA bob avatar * :"+strings.Repeat("x", 2000), // over-long: refused
	)
	for _, ch := range []string{"#go", "#rust"} {
		if d, a := metaOf(t, r, ch, "alice"); d != "Alice Liddell" || a != "https://example.org/a/{size}.png" {
			t.Fatalf("alice in %s: display %q avatar %q", ch, d, a)
		}
	}
	if d, a := metaOf(t, r, "#go", "bob"); d != "" || a != "" {
		t.Fatalf("bob: display %q avatar %q, want neither", d, a)
	}
	if len(r.meta) != 1 {
		t.Fatalf("%d metadata entries kept, want only alice's: %v", len(r.meta), r.meta)
	}

	// Paging reads the same values.
	_, page, _, _ := r.channelPage("#go", 10, "")
	found := false
	for _, m := range page {
		found = found || (m.Nick == "alice" && m.DisplayName == "Alice Liddell")
	}
	if !found {
		t.Fatalf("channelPage lacks alice's display name: %+v", page)
	}

	// It follows a nick change, survives leaving one of two shared channels,
	// and goes when the last shared channel does.
	feed(t, r, ":alice!a@h NICK alice2")
	if d, _ := metaOf(t, r, "#go", "alice2"); d != "Alice Liddell" {
		t.Fatalf("after NICK: display %q", d)
	}
	feed(t, r, ":alice2!a@h PART #rust")
	if d, _ := metaOf(t, r, "#go", "alice2"); d != "Alice Liddell" {
		t.Fatalf("after leaving one shared channel: display %q", d)
	}
	feed(t, r, ":srv METADATA alice2 display-name * :", ":srv METADATA alice2 avatar *")
	if d, a := metaOf(t, r, "#go", "alice2"); d != "" || a != "" || len(r.meta) != 0 {
		t.Fatalf("after unsetting both: display %q avatar %q entries %d", d, a, len(r.meta))
	}
	feed(t, r, ":srv METADATA bob display-name * :Bob", ":bob!b@h QUIT :bye")
	if len(r.meta) != 0 {
		t.Fatalf("a user who quit still has metadata: %v", r.meta)
	}
	feed(t, r, ":srv METADATA alice2 display-name * :Alice", ":AlteredParadox!u@h PART #go")
	if len(r.meta) != 0 {
		t.Fatalf("metadata kept for someone we no longer share a channel with: %v", r.meta)
	}
}

// 774 RPL_METADATASYNCLATER: the sync is asked for after the stated delay,
// once per notice, and not forever if the server keeps putting us off.
func TestMetadataSyncLater(t *testing.T) {
	m, err := NewManager(Config{Addr: "irc.test:6697", TLS: true, Nick: "AlteredParadox"})
	if err != nil {
		t.Fatal(err)
	}
	m.metaSyncs = make(map[string]*metaSync)
	now := time.Unix(1000, 0)
	later := func(line string) { m.noteSyncLater(ircv4.MustParseMessage(line), now) }
	due := func(after time.Duration) string { return wireOf(m.dueMetadataSyncs(now.Add(after))) }

	later(":srv 774 AlteredParadox #bigchan 4")
	if got := due(3 * time.Second); got != "" {
		t.Fatalf("asked before the delay: %q", got)
	}
	if got := due(4 * time.Second); got != "METADATA #bigchan SYNC" {
		t.Fatalf("after the delay: %q", got)
	}
	if got := due(time.Minute); got != "" {
		t.Fatalf("asked twice for one notice: %q", got)
	}
	// No delay given: a second. A huge one is capped.
	later(":srv 774 AlteredParadox #other")
	if got := due(time.Second); got != "METADATA #other SYNC" {
		t.Fatalf("without RetryAfter: %q", got)
	}
	later(":srv 774 AlteredParadox #slow 99999999")
	if got := due(maxMetaSyncDelay); got != "METADATA #slow SYNC" {
		t.Fatalf("capped delay: %q", got)
	}
	// A server that answers every SYNC with another 774 is asked a bounded
	// number of times.
	asked := 1
	for i := 0; i < 20; i++ {
		later(":srv 774 AlteredParadox #bigchan 1")
		if due(time.Second) != "" {
			asked++
		}
	}
	if asked != metaSyncAttempts {
		t.Fatalf("asked %d times, want %d", asked, metaSyncAttempts)
	}
}

// The numerics carry a key's value just as the METADATA message does: the
// published draft notifies with the message, servers on the next revision
// (Ergo 2.19) with 761/766.
func TestRosterMetadataFromNumerics(t *testing.T) {
	r := testRoster()
	feed(t, r,
		joinGo,
		":srv 353 AlteredParadox = #go :alice AlteredParadox",
		":srv 366 AlteredParadox #go :end",
		":srv 761 * alice display-name * :Alice Liddell",
		":srv 761 AlteredParadox alice avatar * :https://example.org/a.png",
		":srv 761 * alice",                   // malformed: ignored
		":srv 766 * alice pronouns :not set", // a key we do not keep
	)
	if d, a := metaOf(t, r, "#go", "alice"); d != "Alice Liddell" || a != "https://example.org/a.png" {
		t.Fatalf("from 761: display %q avatar %q", d, a)
	}
	feed(t, r, ":srv 766 * alice display-name :Key deleted")
	if d, a := metaOf(t, r, "#go", "alice"); d != "" || a == "" {
		t.Fatalf("after 766: display %q avatar %q, want the display name gone and the avatar kept", d, a)
	}
	for line, want := range map[string]bool{
		":srv METADATA alice avatar * :x":      true,
		":srv 761 * alice display-name * :x":   true,
		":srv 766 * alice avatar :Key deleted": true,
		":srv 761 * alice pronouns * :x":       false,
		":srv 762 * alice avatar":              false,
		":srv METADATA alice":                  false,
	} {
		if got := MetadataShown(ircv4.MustParseMessage(line)); got != want {
			t.Errorf("MetadataShown(%q) = %v, want %v", line, got, want)
		}
	}
}

// When a channel's member list completes, the channel is synced: only then
// do we know who was already there, and so only then can their metadata be
// kept. Once per completion, a bounded number of times per connection.
func TestMetadataSyncWhenNamesComplete(t *testing.T) {
	m, err := NewManager(Config{Addr: "irc.test:6697", TLS: true, Nick: "AlteredParadox"})
	if err != nil {
		t.Fatal(err)
	}
	m.metaSyncs = make(map[string]*metaSync)
	now := time.Unix(1000, 0)
	m.noteNamesComplete("#Meta", now)
	m.noteNamesComplete("#meta", now) // the same channel again before it was sent
	if got := wireOf(m.dueMetadataSyncs(now)); got != "METADATA #meta SYNC" {
		t.Fatalf("after NAMES: %q, want one sync of the channel, at once", got)
	}
	if got := wireOf(m.dueMetadataSyncs(now.Add(time.Hour))); got != "" {
		t.Fatalf("synced twice for one NAMES: %q", got)
	}
	// Each later completion is a fresh reason to sync, however many came
	// before: the retry limit is for a server answering "later" in a row.
	for i := 0; i < 20; i++ {
		m.noteNamesComplete("#meta", now)
		if wireOf(m.dueMetadataSyncs(now)) != "METADATA #meta SYNC" {
			t.Fatalf("NAMES completion %d did not sync the channel", i+2)
		}
	}
	// ...and such a run of deferrals ends, then starts over with the next one.
	for i := 0; i < 20; i++ {
		m.noteSyncLater(ircv4.MustParseMessage(":srv 774 AlteredParadox #meta 1"), now)
		m.dueMetadataSyncs(now.Add(time.Second))
	}
	if m.metaSyncs["#meta"].attempts != metaSyncAttempts {
		t.Fatalf("attempts = %d after repeated deferrals, want the limit %d", m.metaSyncs["#meta"].attempts, metaSyncAttempts)
	}
	m.noteNamesComplete("#meta", now)
	if wireOf(m.dueMetadataSyncs(now)) != "METADATA #meta SYNC" || m.metaSyncs["#meta"].attempts != 0 {
		t.Fatal("a fresh NAMES completion after exhausted retries did not start over")
	}
	m.noteNamesComplete("", now)
	if len(m.metaSyncs) != 1 {
		t.Fatalf("%d sync entries, want just the channel's", len(m.metaSyncs))
	}
}

// The table of sync targets is bounded, but targets whose sync has gone out
// give their place up when it fills: the 257th channel looked at on a
// long-lived connection is still synced.
func TestMetadataSyncTableReclaimsFinishedTargets(t *testing.T) {
	m, err := NewManager(Config{Addr: "irc.test:6697", TLS: true, Nick: "AlteredParadox"})
	if err != nil {
		t.Fatal(err)
	}
	m.metaSyncs = make(map[string]*metaSync)
	now := time.Unix(1000, 0)
	for i := 0; i < maxMetaSyncs; i++ {
		m.noteNamesComplete(fmt.Sprintf("#chan%d", i), now)
	}
	if n := len(m.dueMetadataSyncs(now)); n != maxMetaSyncs {
		t.Fatalf("%d syncs sent, want %d", n, maxMetaSyncs)
	}
	m.noteNamesComplete("#one-more", now)
	if got := wireOf(m.dueMetadataSyncs(now)); got != "METADATA #one-more SYNC" {
		t.Fatalf("with the table full of finished targets: %q, want the new channel synced", got)
	}
	// Targets still waiting are not thrown out to make room.
	for i := 0; i < maxMetaSyncs+10; i++ {
		m.noteNamesComplete(fmt.Sprintf("#wait%d", i), now.Add(time.Hour))
	}
	if len(m.metaSyncs) > maxMetaSyncs {
		t.Fatalf("%d entries, over the bound of %d", len(m.metaSyncs), maxMetaSyncs)
	}
}

// The subscription is sent whenever the capability is on and we have not
// subscribed on this connection — also when the server introduces the
// capability after registration, or takes it away and brings it back.
func TestMetadataSubscribesWhenTheCapabilityAppears(t *testing.T) {
	m, err := NewManager(Config{Addr: "irc.test:6697", TLS: true, Nick: "AlteredParadox"})
	if err != nil {
		t.Fatal(err)
	}
	m.metaSyncs = make(map[string]*metaSync)
	now := time.Unix(1000, 0)
	var sent []*ircv4.Message
	room := true
	try := func(msg *ircv4.Message) bool {
		if room {
			sent = append(sent, msg)
		}
		return room
	}
	take := func() string {
		out := wireOf(sent)
		sent = nil
		return out
	}
	m.serviceMetadata(nil, try, now)
	if got := take(); got != "" {
		t.Fatalf("subscribed without the capability: %q", got)
	}
	m.caps.Store(map[string]bool{metadataCap: true}) // CAP NEW ... ACK after registration
	m.serviceMetadata(nil, try, now)
	if got := take(); got != "METADATA * SUB avatar display-name" {
		t.Fatalf("capability enabled: %q", got)
	}
	m.serviceMetadata(nil, try, now)
	if got := take(); got != "" {
		t.Fatalf("subscribed twice: %q", got)
	}
	m.caps.Store(map[string]bool{}) // CAP DEL
	m.serviceMetadata(nil, try, now)
	m.caps.Store(map[string]bool{metadataCap: true})
	m.serviceMetadata(nil, try, now)
	if got := take(); got != "METADATA * SUB avatar display-name" {
		t.Fatalf("after the capability came back: %q", got)
	}
}

// Metadata work runs on the read loop and never waits for the writer: with
// no room in the lane nothing is sent and nothing is lost. The subscription
// and every due sync stay pending and go out, in that order, once there is
// room — and no sync is ever queued ahead of the subscription.
func TestMetadataWorkWaitsForRoomWithoutBlocking(t *testing.T) {
	m, err := NewManager(Config{Addr: "irc.test:6697", TLS: true, Nick: "AlteredParadox"})
	if err != nil {
		t.Fatal(err)
	}
	m.metaSyncs = make(map[string]*metaSync)
	m.caps.Store(map[string]bool{metadataCap: true})
	now := time.Unix(1000, 0)
	var sent []string
	room := 0 // how many more messages the lane takes
	try := func(msg *ircv4.Message) bool {
		if room == 0 {
			return false
		}
		room--
		sent = append(sent, msg.String())
		return true
	}
	names := ircv4.MustParseMessage(":srv 366 AlteredParadox #go :End of /NAMES list.")

	// The lane is full: a member list completes, someone joins. Nothing can
	// be queued, nothing is forgotten.
	m.serviceMetadata(names, try, now)
	m.joinSync("pal", "#rust", now, try)
	if len(sent) != 0 || m.metaSubscribed {
		t.Fatalf("sent %v (subscribed=%v) with no room", sent, m.metaSubscribed)
	}
	// Room for one: the subscription goes first, the syncs wait.
	room = 1
	m.serviceMetadata(nil, try, now.Add(metaChannelDelay))
	if strings.Join(sent, " | ") != "METADATA * SUB avatar display-name" {
		t.Fatalf("with room for one: %v, want the subscription alone", sent)
	}
	// Room again: both channels are synced (the join fell back to its
	// channel, since its own request could not be queued).
	room = 10
	m.serviceMetadata(nil, try, now.Add(metaChannelDelay))
	got := append([]string(nil), sent[1:]...)
	slices.Sort(got)
	if strings.Join(got, " | ") != "METADATA #go SYNC | METADATA #rust SYNC" {
		t.Fatalf("once there was room: %v, want both channels synced", got)
	}
	m.serviceMetadata(nil, try, now.Add(time.Hour))
	if len(sent) != 3 {
		t.Fatalf("something was sent twice: %v", sent)
	}
}

// A newcomer's existing metadata is asked for, within a budget; a flood of
// joins falls back to one sync of the channel.
func TestMetadataJoinSyncBudget(t *testing.T) {
	m, err := NewManager(Config{Addr: "irc.test:6697", TLS: true, Nick: "AlteredParadox"})
	if err != nil {
		t.Fatal(err)
	}
	m.metaSyncs = make(map[string]*metaSync)
	now := time.Unix(1000, 0)
	var sent []string
	try := func(msg *ircv4.Message) bool {
		sent = append(sent, msg.String())
		return true
	}
	m.joinSync("pal", "#go", now, try)
	if len(sent) != 0 || len(m.metaSyncs) != 0 {
		t.Fatal("a sync was requested or scheduled without the capability")
	}
	m.caps.Store(map[string]bool{metadataCap: true})
	m.serviceMetadata(nil, try, now) // subscribes
	sent = nil
	m.joinSync("pal", "#go", now, try)
	if strings.Join(sent, "|") != "METADATA pal SYNC" {
		t.Fatalf("first join: %v", sent)
	}
	for i := 0; i < 200; i++ {
		m.joinSync("n"+string(rune('a'+i%26)), "#go", now, try)
	}
	if len(sent) != metaJoinBurst {
		t.Fatalf("%d per-user syncs in a join flood, want the budget of %d", len(sent), metaJoinBurst)
	}
	if got := wireOf(m.dueMetadataSyncs(now.Add(metaChannelDelay))); got != "METADATA #go SYNC" {
		t.Fatalf("after the flood: %q, want one sync of the channel", got)
	}
	// The budget refills with time.
	sent = nil
	m.joinSync("late", "#go", now.Add(3*metaJoinRefill), try)
	if strings.Join(sent, "|") != "METADATA late SYNC" {
		t.Fatalf("after the budget had time to refill: %v", sent)
	}
}

func TestCleanDisplayName(t *testing.T) {
	for in, want := range map[string]string{
		"  Alice Liddell ":        "Alice Liddell",
		"Zoë 🦊":                   "Zoë 🦊",
		"":                        "",
		"line\nbreak":             "",
		"\x02bold\x02":            "",
		"evil\u202egnp.exe":       "", // right-to-left override
		strings.Repeat("x", 129):  "",
		string([]byte{0xff, 'a'}): "",
		strings.Repeat("y", 128):  strings.Repeat("y", 128),
	} {
		if got := cleanDisplayName(in); got != want {
			t.Errorf("cleanDisplayName(%q) = %q, want %q", in, got, want)
		}
	}
}

// Optional metadata requests have a lane of their own, served last. They
// never occupy the internal lane (which the protocol's required traffic
// queues on), and the writer takes them only when nothing else is waiting —
// behind what the user sends, so a steady trickle of metadata work in a
// busy channel cannot hold up a message or a PART.
func TestMetadataGoesBehindEverythingElse(t *testing.T) {
	m, err := NewManager(Config{Addr: "irc.test:6697", TLS: true, Nick: "AlteredParadox"})
	if err != nil {
		t.Fatal(err)
	}
	m.metaSyncs = make(map[string]*metaSync)
	m.caps.Store(map[string]bool{metadataCap: true})
	lc := &liveConn{internal: make(chan *ircv4.Message, 16), optional: make(chan *ircv4.Message, optionalLane)}
	now := time.Unix(1000, 0)
	// Far more metadata work than its lane holds.
	for i := 0; i < 100; i++ {
		m.noteNamesComplete(fmt.Sprintf("#chan%d", i), now)
	}
	m.serviceMetadata(nil, lc.trySend, now)
	if len(lc.internal) != 0 {
		t.Fatalf("%d metadata messages on the internal lane, want none", len(lc.internal))
	}
	if len(lc.optional) != optionalLane {
		t.Fatalf("%d queued on the optional lane, want it full (%d)", len(lc.optional), optionalLane)
	}
	waiting := 0
	for _, s := range m.metaSyncs {
		if s.waiting {
			waiting++
		}
	}
	if waiting == 0 {
		t.Fatal("metadata work that did not fit was dropped instead of kept")
	}

	// The writer's order: the protocol's own traffic, then the user's, and
	// only then optional work — however much of it is queued.
	urgent := make(chan *ircv4.Message, 1)
	out := make(chan *ircv4.Message, 4)
	lc.internal <- newMsg("CAP", "REQ", "sasl")
	out <- newMsg("PRIVMSG", "#go", "hello")
	out <- newMsg("PART", "#go")
	var order []string
	for i := 0; i < 4; i++ {
		msg, _, ok := nextOutbound(context.Background(), urgent, lc.internal, out, lc.optional)
		if !ok {
			t.Fatal("writer stopped")
		}
		order = append(order, msg.Command)
	}
	if strings.Join(order, " ") != "CAP PRIVMSG PART METADATA" {
		t.Fatalf("writer order = %v, want the user's messages ahead of metadata", order)
	}
}

// Leaving a channel forgets the metadata of the people seen only there, and
// nobody else's. A departure from a channel we do not track changes nothing.
func TestLeavingAChannelDropsOnlyItsMetadata(t *testing.T) {
	r := testRoster()
	feed(t, r,
		joinGo,
		":srv 353 AlteredParadox = #go :alice bob AlteredParadox",
		":srv 366 AlteredParadox #go :end",
		":AlteredParadox!u@h JOIN #rust",
		":srv 353 AlteredParadox = #rust :alice carol AlteredParadox",
		":srv 366 AlteredParadox #rust :end",
		":AlteredParadox!u@h JOIN #zig",
		":srv 353 AlteredParadox = #zig :dave", // NAMES still arriving
		":srv METADATA alice display-name * :Alice",
		":srv METADATA bob display-name * :Bob",
		":srv METADATA carol display-name * :Carol",
		":srv METADATA dave display-name * :Dave",
	)
	if len(r.meta) != 4 {
		t.Fatalf("%d metadata entries, want 4: %v", len(r.meta), r.meta)
	}
	feed(t, r, ":AlteredParadox!u@h PART #elsewhere,#elsewhere", ":op!o@h KICK #elsewhere AlteredParadox,AlteredParadox")
	if len(r.meta) != 4 {
		t.Fatalf("leaving an untracked channel changed the metadata: %v", r.meta)
	}
	feed(t, r, ":AlteredParadox!u@h PART #go,#go")
	if _, ok := r.meta["bob"]; ok || len(r.meta) != 3 {
		t.Fatalf("after leaving #go: %v, want alice, carol and dave", r.meta)
	}
	feed(t, r, ":op!o@h KICK #zig AlteredParadox")
	if _, ok := r.meta["dave"]; ok || len(r.meta) != 2 {
		t.Fatalf("after being kicked from #zig: %v, want alice and carol", r.meta)
	}
	feed(t, r, ":AlteredParadox!u@h PART #rust")
	if len(r.meta) != 0 {
		t.Fatalf("after leaving the last channel: %v", r.meta)
	}
}

// One line can remove several people, or take us out of several channels.
// Metadata is settled once, against the roster as the whole line leaves it:
// whoever is still in a channel with us — a NAMES reply still arriving
// counts — keeps theirs.
func TestOneDepartureLineSettlesMetadataOnce(t *testing.T) {
	r := testRoster()
	feed(t, r,
		joinGo,
		":srv 353 AlteredParadox = #go :alice bob carol erin frank AlteredParadox",
		":srv 366 AlteredParadox #go :end",
		":AlteredParadox!u@h JOIN #rust",
		":srv 353 AlteredParadox = #rust :bob dave AlteredParadox",
		":srv 366 AlteredParadox #rust :end",
		":AlteredParadox!u@h JOIN #zig",
		":srv 353 AlteredParadox = #zig :carol", // NAMES still arriving
	)
	for _, nick := range []string{"alice", "bob", "carol", "dave", "erin", "frank"} {
		feed(t, r, ":srv METADATA "+nick+" display-name * :"+strings.ToUpper(nick))
	}
	held := func() string {
		var nicks []string
		for k := range r.meta {
			nicks = append(nicks, k)
		}
		slices.Sort(nicks)
		return strings.Join(nicks, " ")
	}
	// Three people out of #go: alice was nowhere else, bob is in #rust,
	// carol is in the NAMES reply for #zig.
	feed(t, r, ":op!o@h KICK #go alice,bob,carol")
	if got := held(); got != "bob carol dave erin frank" {
		t.Fatalf("after the kick from #go: metadata for %q", got)
	}
	// The channel[i]/nick[i] form: each was only in the channel named.
	feed(t, r, ":op!o@h KICK #go,#rust erin,dave")
	if got := held(); got != "bob carol frank" {
		t.Fatalf("after the kick from two channels: metadata for %q", got)
	}
	// We leave both: frank was only in #go, bob only in #rust by now.
	feed(t, r, ":AlteredParadox!u@h PART #go,#rust")
	if got := held(); got != "carol" {
		t.Fatalf("after leaving #go and #rust: metadata for %q", got)
	}
}

// One departure line costs work in proportion to the roster, whatever it
// lists.
func TestLeavingAChannelAtRosterLimits(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a roster at its limits")
	}
	r := testRoster()
	for i := 0; i < maxRosterChannels; i++ {
		feed(t, r, fmt.Sprintf(":AlteredParadox!u@h JOIN #c%d", i))
	}
	// Everyone with metadata is in #c0 and nowhere else. (Put in place
	// directly, to keep the setup short.)
	c0 := r.chans[r.foldKey("#c0")]
	for i := 0; i < maxMetaUsers; i++ {
		nick := fmt.Sprintf("u%d", i)
		c0.members[nick] = Member{Nick: nick}
		r.meta[nick] = userMeta{displayName: "User"}
	}
	if len(r.meta) != maxMetaUsers || len(r.chans) != maxRosterChannels {
		t.Fatalf("built %d metadata entries in %d channels", len(r.meta), len(r.chans))
	}
	repeated := strings.TrimSuffix(strings.Repeat("#c0,", 2000), ",")
	start := time.Now()
	feed(t, r, ":AlteredParadox!u@h PART "+repeated, ":op!o@h KICK #gone "+strings.TrimSuffix(strings.Repeat("AlteredParadox,", 500), ","))
	took := time.Since(start)
	t.Logf("the departure took %v", took)
	if took > time.Second {
		t.Errorf("the departure took %v", took)
	}
	if len(r.meta) != 0 || len(r.chans) != maxRosterChannels-1 {
		t.Errorf("left with %d metadata entries in %d channels", len(r.meta), len(r.chans))
	}

	// Somebody else's departure, listed many times over: they leave once,
	// and the rest of the line changes nothing.
	for _, ch := range []string{"#c1", "#c2", "#c3"} {
		r.chans[r.foldKey(ch)].members["bob"] = Member{Nick: "bob"}
	}
	r.meta["bob"] = userMeta{displayName: "Bob"}
	start = time.Now()
	feed(t, r,
		":bob!b@h PART "+strings.TrimSuffix(strings.Repeat("#c1,", 2000), ","),
		":op!o@h KICK #c2 "+strings.TrimSuffix(strings.Repeat("bob,", 2000), ","))
	took = time.Since(start)
	t.Logf("someone else's repeated departure took %v", took)
	if took > 250*time.Millisecond {
		t.Errorf("someone else's repeated departure took %v", took)
	}
	if _, ok := r.meta["bob"]; !ok {
		t.Error("metadata dropped for someone still in a channel with us")
	}

	// Many different departures on one line: we leave many channels that
	// each hold people with metadata, and many such people are removed
	// from one channel.
	var left, kicked []string
	for i := 1000; i < 2000; i++ {
		ch := fmt.Sprintf("#c%d", i)
		left = append(left, ch)
		for j := 0; j < 4; j++ {
			nick := fmt.Sprintf("p%d-%d", i, j)
			r.chans[r.foldKey(ch)].members[nick] = Member{Nick: nick}
			r.meta[nick] = userMeta{displayName: "User"}
		}
	}
	for i := 0; i < 4000; i++ {
		nick := fmt.Sprintf("k%d", i)
		kicked = append(kicked, nick)
		r.chans[r.foldKey("#c5")].members[nick] = Member{Nick: nick}
		r.meta[nick] = userMeta{displayName: "User"}
	}
	start = time.Now()
	feed(t, r,
		":AlteredParadox!u@h PART "+strings.Join(left, ","),
		":op!o@h KICK #c5 "+strings.Join(kicked, ","))
	took = time.Since(start)
	t.Logf("many departures on one line took %v", took)
	if took > 250*time.Millisecond {
		t.Errorf("many departures on one line took %v", took)
	}
	if len(r.meta) != 1 || len(r.chans) != maxRosterChannels-1001 {
		t.Errorf("left with %d metadata entries in %d channels", len(r.meta), len(r.chans))
	}
}
