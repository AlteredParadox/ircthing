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
	"testing"
	"time"

	"ircthing/internal/irc"
	"ircthing/internal/store"

	ircv4 "gopkg.in/irc.v4"
	"slices"
	"strings"
)

// +channel-context: a private PRIVMSG/NOTICE naming the channel it belongs
// to is filed there — but only when the tag is on a private message, names
// a channel we are in, and (roster known) comes from a member of it.
func TestChannelContextRouting(t *testing.T) {
	inGo := map[string][]irc.Member{
		"#go": {{Nick: "AlteredParadox"}, {Nick: "Bot"}, {Nick: "alice"}},
		// NAMES never fetched (no-implicit-names), but two people have joined
		// since we did: a partial list, not proof of who is absent.
		"#lazy":  {{Nick: "AlteredParadox"}, {Nick: "carol"}, {Nick: "dave"}},
		"#other": {{Nick: "AlteredParadox"}, {Nick: "alice"}},
	}
	c := &fakeConn{name: "libera", nick: "AlteredParadox", chans: inGo, partialNames: map[string]bool{"#lazy": true}}
	cases := []struct {
		name, line string
		want       string // "" = tag not honoured
	}{
		{"bot notice in context", "@+channel-context=#go :bot!b@h NOTICE AlteredParadox :I'm helping.", "#go"},
		{"privmsg in context", "@+channel-context=#go :bot!b@h PRIVMSG AlteredParadox :hi", "#go"},
		{"pre-ratification tag name", "@+draft/channel-context=#go :bot!b@h NOTICE AlteredParadox :hi", "#go"},
		{"member list incomplete: accepted", "@+channel-context=#lazy :bot!b@h NOTICE AlteredParadox :hi", "#lazy"},
		{"sender not in that channel", "@+channel-context=#other :bot!b@h NOTICE AlteredParadox :hi", ""},
		{"channel we are not in", "@+channel-context=#elsewhere :bot!b@h NOTICE AlteredParadox :hi", ""},
		{"value is not a channel", "@+channel-context=alice :bot!b@h NOTICE AlteredParadox :hi", ""},
		{"on a channel message: ignored", "@+channel-context=#other :alice!a@h PRIVMSG #go :hi", ""},
		{"on a statusmsg: ignored", "@+channel-context=#other :alice!a@h PRIVMSG @#go :hi", ""},
		{"not a message", "@+channel-context=#go :bot!b@h TAGMSG AlteredParadox", ""},
		{"ctcp probe", "@+channel-context=#go :bot!b@h PRIVMSG AlteredParadox :\x01VERSION\x01", ""},
		{"ctcp action is conversation", "@+channel-context=#go :bot!b@h PRIVMSG AlteredParadox :\x01ACTION nods\x01", "#go"},
		{"no tag", ":bot!b@h NOTICE AlteredParadox :hi", ""},
	}
	for _, tc := range cases {
		got, ok := channelContext(ircv4.MustParseMessage(tc.line), c)
		if (tc.want == "") == ok || got != tc.want {
			t.Errorf("%s: channelContext = %q, %v; want %q", tc.name, got, ok, tc.want)
		}
	}

	// Routing: live and replayed alike land in the channel, not the lobby
	// or the sender's query.
	ev := irc.Event{Network: "libera", Kind: irc.EventMessage,
		Msg: ircv4.MustParseMessage("@+channel-context=#go :bot!b@h NOTICE AlteredParadox :I'm helping.")}
	if got, ok := persistBuffer(ev, c, false, nil, nil); !ok || got != "#go" {
		t.Fatalf("live: buffer = %q, %v; want #go", got, ok)
	}
	if got, ok := persistBuffer(ev, c, true, &histBatch{target: "bot"}, nil); !ok || got != "#go" {
		t.Fatalf("replay: buffer = %q, %v; want #go", got, ok)
	}
}

func replyHarness(t *testing.T, caps map[string]bool) (*Hub, *fakeConn, *Session, context.Context) {
	t.Helper()
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event), name: "libera", nick: "AlteredParadox", caps: caps}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	t.Cleanup(s.Close)
	return h, conn, s, ctx
}

// A send with reply_to carries "+reply=<msgid>" on its first line, and —
// without echo-message — the locally stored copy keeps the tag so our own
// reply still shows what it answers.
func TestSendReplyTag(t *testing.T) {
	h, conn, s, ctx := replyHarness(t, map[string]bool{"message-tags": true})

	s.Handle(ctx, request(t, "send", 1, SendData{Network: "libera", Target: "#go", Text: "first\nsecond", ReplyTo: "abc123"}))
	recv(t, s, "ok", "event")
	sent := conn.sentMsgs()
	if len(sent) != 2 || sent[0].Tags["+reply"] != "abc123" || len(sent[1].Tags) != 0 {
		t.Fatalf("sent = %v, want +reply on the first line only", sent)
	}
	msgs, err := h.store.Latest(ctx, "libera", "#go", 5)
	if err != nil || len(msgs) != 2 {
		t.Fatalf("stored = %+v (err %v)", msgs, err)
	}
	if first := ircv4.MustParseMessage(msgs[0].Raw); first.Tags["+reply"] != "abc123" {
		t.Fatalf("stored first line = %q, want the +reply tag kept", msgs[0].Raw)
	}
	if second := ircv4.MustParseMessage(msgs[1].Raw); len(second.Tags) != 0 {
		t.Fatalf("stored second line = %q, want no tags", msgs[1].Raw)
	}
}

// As one draft/multiline batch the tag goes on the message as a whole.
func TestSendReplyTagMultiline(t *testing.T) {
	_, conn, s, ctx := replyHarness(t, map[string]bool{"message-tags": true, "draft/multiline": true, "echo-message": true})
	s.Handle(ctx, request(t, "send", 1, SendData{Network: "libera", Target: "#go", Text: "a\nb", ReplyTo: "abc123"}))
	recv(t, s, "ok")
	conn.mu.Lock()
	defer conn.mu.Unlock()
	if len(conn.mlTags) != 1 || conn.mlTags[0]["+reply"] != "abc123" {
		t.Fatalf("multiline tags = %v", conn.mlTags)
	}
}

// Where the tag cannot be sent the message still goes out, untagged.
func TestSendReplyTagDropped(t *testing.T) {
	cases := []struct {
		name string
		caps map[string]bool
		deny bool
		id   string
	}{
		{"no message-tags", map[string]bool{}, false, "abc123"},
		{"blocked by CLIENTTAGDENY", map[string]bool{"message-tags": true}, true, "abc123"},
		{"msgid with a space", map[string]bool{"message-tags": true}, false, "abc 123"},
	}
	for _, tc := range cases {
		_, conn, s, ctx := replyHarness(t, tc.caps)
		if tc.deny {
			conn.denyTags = map[string]bool{"reply": true}
		}
		s.Handle(ctx, request(t, "send", 1, SendData{Network: "libera", Target: "#go", Text: "hello", ReplyTo: tc.id}))
		recv(t, s, "ok", "event")
		if sent := conn.sentMsgs(); len(sent) != 1 || len(sent[0].Tags) != 0 || sent[0].Trailing() != "hello" {
			t.Fatalf("%s: sent = %v, want the bare message", tc.name, sent)
		}
	}
}

// around_msgid centers a page on a message known only by msgid (the parent
// of a reply that is not loaded).
func TestHistoryAroundMsgID(t *testing.T) {
	h, _, s, ctx := replyHarness(t, nil)
	for i, id := range []string{"m1", "m2", "m3", "m4", "m5"} {
		if _, err := h.store.Append(ctx, "libera", "#go", store.Message{
			Time: time.UnixMilli(int64(1000 * (i + 1))), MsgID: id, Sender: "bob", Command: "PRIVMSG", Raw: ":bob!u@h PRIVMSG #go :" + id,
		}); err != nil {
			t.Fatal(err)
		}
	}
	s.Handle(ctx, request(t, "get_history", 1, HistoryReq{Network: "libera", Buffer: "#go", AroundMsgID: "m3", Limit: 3}))
	page := decode[HistoryData](t, recv(t, s, "history"))
	var ids []string
	for _, m := range page.Messages {
		ids = append(ids, m.MsgID)
	}
	found := false
	for _, id := range ids {
		found = found || id == "m3"
	}
	if !found || len(ids) == 0 || len(ids) > 3 {
		t.Fatalf("around m3 = %v, want a window of at most 3 containing m3", ids)
	}
	s.Handle(ctx, request(t, "get_history", 2, HistoryReq{Network: "libera", Buffer: "#go", AroundMsgID: "nope"}))
	if got := decode[ErrorData](t, recv(t, s, "error")); got.Code != "unknown_msgid" {
		t.Fatalf("unknown msgid: error code = %q", got.Code)
	}
}

// A private message filed in a channel by +channel-context must still be
// reachable by its redaction — a private REDACT, like the message — or the
// deleted text stays readable in the channel. An ordinary channel message
// is never redacted by a private REDACT that merely names its msgid.
func TestChannelContextMessageCanBeRedacted(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{
		ch: make(chan irc.Event, 8), name: "libera", nick: "AlteredParadox",
		chans: map[string][]irc.Member{"#go": {{Nick: "AlteredParadox"}, {Nick: "bot"}, {Nick: "alice"}}},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	defer s.Close()
	feed := func(line string) {
		conn.ch <- irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
	}

	feed("@msgid=ctx1;+channel-context=#go :bot!b@h NOTICE AlteredParadox :the secret answer")
	if ev := decode[EventData](t, recv(t, s, "event")); ev.Buffer != "#go" {
		t.Fatalf("context message filed in %q, want #go", ev.Buffer)
	}
	feed("@msgid=plain1 :alice!a@h PRIVMSG #go :an ordinary channel message")
	recv(t, s, "event")

	feed(":bot!b@h REDACT AlteredParadox ctx1 :oops")
	red := decode[RedactData](t, recv(t, s, "redact"))
	if red.Buffer != "#go" || red.MsgID != "ctx1" {
		t.Fatalf("redact push = %+v, want it for #go", red)
	}
	msgs, err := h.store.Latest(ctx, "libera", "#go", 10)
	if err != nil || len(msgs) != 2 || !msgs[0].Redacted || msgs[0].Raw != "" {
		t.Fatalf("stored after the redaction: %+v (err %v), want the context message scrubbed", msgs, err)
	}

	// A private REDACT naming an ordinary message's msgid reaches nothing.
	feed(":bot!b@h REDACT AlteredParadox plain1 :not mine to delete")
	expectSilence(t, s)
	if msgs, _ := h.store.Latest(ctx, "libera", "#go", 10); msgs[1].Redacted {
		t.Fatal("a private REDACT scrubbed an ordinary channel message")
	}
}

// A replay batch for a private conversation can change a CHANNEL: a
// +channel-context message it recovers is filed there, and a REDACT it
// carries scrubs one filed there earlier. A browser with the channel loaded
// has to be told, or it keeps showing the deleted text (and never shows the
// recovered message) — the batch's own announcement names only the query.
func TestChannelContextReplayRefreshesTheChannel(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{
		ch: make(chan irc.Event, 16), name: "libera", nick: "AlteredParadox",
		chans: map[string][]irc.Member{"#go": {{Nick: "AlteredParadox"}, {Nick: "bot"}, {Nick: "alice"}}},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	defer s.Close()
	feed := func(lines ...string) {
		for _, line := range lines {
			conn.ch <- irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
		}
	}
	changed := func(why string) []string {
		t.Helper()
		var got []string
		for range 2 {
			got = append(got, decode[HistoryChangedData](t, recv(t, s, "history_changed")).Buffer)
		}
		slices.Sort(got)
		if strings.Join(got, ",") != "#go,bot" {
			t.Fatalf("%s: history_changed for %v, want both #go and bot", why, got)
		}
		return got
	}

	// Live: the private answer is filed in #go, where the client has it loaded.
	feed("@msgid=ctx1;time=2026-07-15T00:00:01.000Z;+channel-context=#go :bot!b@h NOTICE AlteredParadox :the secret answer")
	recv(t, s, "event")

	// Replay of the conversation with bot: the deletion of that message, and
	// another context message we missed.
	feed(
		":srv BATCH +h1 chathistory bot",
		"@batch=h1;time=2026-07-15T00:00:02.000Z :bot!b@h REDACT AlteredParadox ctx1 :oops",
	)
	// The deletion reaches clients as a tombstone at once — not only at the
	// batch's close, which a dropped connection would never reach.
	if red := decode[RedactData](t, recv(t, s, "redact")); red.Buffer != "#go" || red.MsgID != "ctx1" {
		t.Fatalf("redact push during replay = %+v, want ctx1 in #go", red)
	}
	feed(
		"@batch=h1;msgid=ctx2;time=2026-07-15T00:00:03.000Z;+channel-context=#go :bot!b@h NOTICE AlteredParadox :a second answer",
		":srv BATCH -h1",
	)
	changed("replayed context message")
	msgs, err := h.store.Latest(ctx, "libera", "#go", 10)
	if err != nil || len(msgs) != 2 || !msgs[0].Redacted || msgs[1].MsgID != "ctx2" {
		t.Fatalf("#go after the replay: %+v (err %v), want ctx1 scrubbed and ctx2 filed", msgs, err)
	}
}

// A channel's history batch files channel messages, and a private one only
// through a +channel-context that is honoured and that the stored line
// keeps. A line addressed to us that turns up in a channel's batch any other
// way is not filed anywhere: in the channel nothing would mark it private.
func TestChannelBatchFilesNoUnmarkedPrivateLine(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{
		ch: make(chan irc.Event, 8), name: "libera", nick: "AlteredParadox",
		chans: map[string][]irc.Member{"#go": {{Nick: "AlteredParadox"}, {Nick: "bot"}}},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	defer s.Close()
	for _, line := range []string{
		":srv BATCH +h1 chathistory #go",
		"@batch=h1;msgid=ch1;time=2026-07-15T00:00:01.000Z :bot!b@h PRIVMSG #go :to the channel",
		"@batch=h1;msgid=plain1;time=2026-07-15T00:00:02.000Z :bot!b@h PRIVMSG AlteredParadox :to us, no tag",
		"@batch=h1;msgid=big1;time=2026-07-15T00:00:03.000Z;+channel-context=#go;p=" + strings.Repeat("x", store.MaxMessageBytes) +
			" :bot!b@h PRIVMSG AlteredParadox :to us, with more tags than are kept",
		"@batch=h1;msgid=ctx1;time=2026-07-15T00:00:04.000Z;+channel-context=#go :bot!b@h PRIVMSG AlteredParadox :to us, in context",
		"@batch=h1;msgid=ops1;time=2026-07-15T00:00:05.000Z :bot!b@h PRIVMSG @#go :to the channel's operators",
		"@batch=h1;msgid=own1;time=2026-07-15T00:00:06.000Z :AlteredParadox!u@h PRIVMSG #go :our own line",
		":srv BATCH -h1",
	} {
		conn.ch <- irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
	}
	if got := decode[HistoryChangedData](t, recv(t, s, "history_changed")).Buffer; got != "#go" {
		t.Fatalf("history_changed for %q, want #go", got)
	}
	msgs, err := h.store.Latest(ctx, "libera", "#go", 10)
	var ids []string
	for _, m := range msgs {
		ids = append(ids, m.MsgID)
	}
	if got := strings.Join(ids, " "); err != nil || got != "ch1 ctx1 ops1 own1" {
		t.Fatalf("#go after the batch: %q (err %v), want ch1 ctx1 ops1 own1", got, err)
	}
	if h.eventDataFor(msgs[0]).Private || !h.eventDataFor(msgs[1]).Private {
		t.Errorf("private marks: ch1 %v, ctx1 %v; want false, true", h.eventDataFor(msgs[0]).Private, h.eventDataFor(msgs[1]).Private)
	}
	for _, msgid := range []string{"plain1", "big1"} {
		if row, found, err := h.store.MessageByMsgID(ctx, "libera", msgid); err != nil || found {
			t.Errorf("%s: stored in %q (found %v, err %v), want it not filed", msgid, row.Target, found, err)
		}
	}
}

// The hub flags private-in-channel rows itself, with the network's own
// channel types — the browser has neither those nor the status prefixes.
func TestEventDataMarksPrivateRows(t *testing.T) {
	h := newTestHub(t)
	conn := &plusChannels{fakeConn: &fakeConn{ch: make(chan irc.Event, 1), name: "ircnet", nick: "AlteredParadox"}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "ircnet")
	row := func(buffer, raw string) store.Message {
		return store.Message{Network: "ircnet", Target: buffer, Command: "NOTICE", Sender: "bot", Raw: raw}
	}
	for _, tc := range []struct {
		name string
		m    store.Message
		want bool
	}{
		{"private notice filed in a + channel", row("+modeless", "@+channel-context=+modeless :bot!b@h NOTICE AlteredParadox :help"), true},
		{"after that channel was renamed", row("+renamed", "@+channel-context=+modeless :bot!b@h NOTICE AlteredParadox :help"), true},
		{"a message to the + channel itself", row("+modeless", "@+channel-context=+modeless :bot!b@h NOTICE +modeless :hi"), false},
		{"the same line in the sender's query", row("bot", "@+channel-context=+modeless :bot!b@h NOTICE AlteredParadox :help"), false},
		{"no tag", row("+modeless", ":bot!b@h NOTICE AlteredParadox :help"), false},
	} {
		if got := h.eventDataFor(tc.m).Private; got != tc.want {
			t.Errorf("%s: private = %v, want %v", tc.name, got, tc.want)
		}
	}
	// Without the network's channel types — no connection object, or one
	// whose ISUPPORT has not arrived yet — the mark fails closed: a private
	// row in a "+" channel is still flagged, though the default types do not
	// know "+" channels.
	for _, tc := range []struct {
		name string
		m    store.Message
		want bool
	}{
		{"default-type channel", store.Message{Network: "gone", Target: "#go", Command: "PRIVMSG", Raw: "@+channel-context=#go :bot!b@h PRIVMSG me :help"}, true},
		{"+ channel, types unknown", store.Message{Network: "gone", Target: "+modeless", Command: "NOTICE", Raw: "@+channel-context=+modeless :bot!b@h NOTICE me :help"}, true},
		{"the sender's query", store.Message{Network: "gone", Target: "bot", Command: "NOTICE", Raw: "@+channel-context=+modeless :bot!b@h NOTICE me :help"}, false},
		{"our own message in the recipient's query", store.Message{Network: "gone", Target: "bot", Command: "PRIVMSG", Raw: "@+channel-context=#go :me!m@h PRIVMSG bot :hi"}, false},
		{"the server buffer", store.Message{Network: "gone", Target: "*", Command: "NOTICE", Raw: "@+channel-context=+modeless :bot!b@h NOTICE me :help"}, false},
		{"a channel message", store.Message{Network: "gone", Target: "#go", Command: "PRIVMSG", Raw: "@+channel-context=#go :bot!b@h PRIVMSG #go :hi"}, false},
		{"no tag", store.Message{Network: "gone", Target: "+modeless", Command: "NOTICE", Raw: ":bot!b@h NOTICE me :help"}, false},
	} {
		if got := h.eventDataFor(tc.m).Private; got != tc.want {
			t.Errorf("types unknown, %s: private = %v, want %v", tc.name, got, tc.want)
		}
	}
	// The same holds for a live connection before its ISUPPORT is in.
	conn.typesUnknown = true
	early := store.Message{Network: "ircnet", Target: "!safechan", Command: "NOTICE", Raw: "@+channel-context=!safechan :bot!b@h NOTICE AlteredParadox :help"}
	if !h.eventDataFor(early).Private {
		t.Error("before ISUPPORT: a private row in a ! channel is not flagged")
	}
}

// plusChannels is a connection whose network also has "+" channels.
type plusChannels struct{ *fakeConn }

func (p *plusChannels) IsChannel(target string) bool {
	return target != "" && strings.ContainsRune("#&+", rune(target[0]))
}

// A stored private-in-channel row is recognised by what it is — a private
// line in a channel buffer — not by its tag still naming the buffer, which
// stops being true when the channel is renamed. A channel message that
// merely carries the tag never qualifies, whatever its spelling.
func TestPrivateInChannel(t *testing.T) {
	c := &fakeConn{name: "libera", nick: "AlteredParadox"}
	for _, tc := range []struct {
		line, buffer string
		want         bool
	}{
		{"@+channel-context=#go :bot!b@h NOTICE AlteredParadox :help", "#go", true},
		{"@+channel-context=#go :bot!b@h NOTICE AlteredParadox :help", "#golang", true}, // renamed since
		{"@+draft/channel-context=#go :bot!b@h PRIVMSG AlteredParadox :help", "#go", true},
		{"@+channel-context=#go :bot!b@h PRIVMSG #GO :hi", "#go", false},  // a channel message, other spelling
		{"@+channel-context=#go :bot!b@h PRIVMSG @#go :hi", "#go", false}, // STATUSMSG
		{"@+channel-context=#go :bot!b@h NOTICE AlteredParadox :help", "bot", false},
		{":bot!b@h NOTICE AlteredParadox :help", "#go", false},
		{"@+channel-context=#go :bot!b@h TAGMSG AlteredParadox", "#go", false},
	} {
		if got := privateInChannel(ircv4.MustParseMessage(tc.line), tc.buffer, c); got != tc.want {
			t.Errorf("privateInChannel(%q in %q) = %v, want %v", tc.line, tc.buffer, got, tc.want)
		}
	}
}

// Whether the tag is honoured depends on who is in the channel right now.
// If the sender has left by the time history is replayed, the replayed
// line must rejoin the copy stored when it arrived live — not be filed a
// second time under the sender's query or the server buffer.
func TestChannelContextReplayStaysWithTheLiveCopy(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()
	line := "@msgid=ctx1;time=2026-07-15T00:00:01.000Z;+channel-context=#go :bot!b@h NOTICE AlteredParadox :I'm helping."
	ev := irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}

	then := &fakeConn{name: "libera", nick: "AlteredParadox",
		chans: map[string][]irc.Member{"#go": {{Nick: "AlteredParadox"}, {Nick: "bot"}, {Nick: "alice"}}}}
	if err := h.persistEvent(ctx, then, ev, false, nil); err != nil {
		t.Fatal(err)
	}
	// The bot has since left #go; the same line comes back in the history of
	// our conversation with it.
	now := &fakeConn{name: "libera", nick: "AlteredParadox",
		chans: map[string][]irc.Member{"#go": {{Nick: "AlteredParadox"}, {Nick: "alice"}}}}
	if _, honoured := channelContext(ev.Msg, now); honoured {
		t.Fatal("test setup: the tag should no longer be honoured by membership")
	}
	if err := h.persistEvent(ctx, now, ev, true, &histBatch{target: "bot"}); err != nil {
		t.Fatal(err)
	}
	for buffer, want := range map[string]int{"#go": 1, "bot": 0, "*": 0} {
		if msgs, _ := h.store.Latest(ctx, "libera", buffer, 10); len(msgs) != want {
			t.Fatalf("%q holds %d rows after the replay, want %d", buffer, len(msgs), want)
		}
	}
}

// InChannel mirrors the manager's: the fake's rosters are complete unless a
// test lists the channel in partialNames ("NAMES not received yet").
func (f *fakeConn) InChannel(channel, nick string) (member, known, joined bool) {
	ms, ok := f.chans[channel]
	if !ok {
		return false, false, false
	}
	for _, m := range ms {
		if foldRFC1459(m.Nick) == foldRFC1459(nick) {
			member = true
		}
	}
	return member, !f.partialNames[channel], true
}

// A line too long to keep whole is stored shortened, and as a line still:
// what is read back parses. While the tags leave room it is the text that is
// cut, so a private message filed in a channel stays there, marked private,
// and its redaction finds it. Tags that fill the limit by themselves (twice
// what the spec allows them) are not kept, and a message that would lose
// its +channel-context that way is not filed in the channel to begin with:
// it goes where it would without the tag, the sender's query. A stored row
// that does not parse is read as an ordinary row.
func TestOverlongLineIsStoredAsALine(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{
		ch: make(chan irc.Event, 8), name: "libera", nick: "AlteredParadox",
		chans: map[string][]irc.Member{"#go": {{Nick: "AlteredParadox"}, {Nick: "bot"}}},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	defer s.Close()
	// feed sends a private message whose tags part ("@" to its space) is
	// tagBytes long, and returns the row it was stored as, in buffer.
	feed := func(msgid string, tagBytes int, text, buffer string) store.Message {
		t.Helper()
		tags := "msgid=" + msgid + ";+channel-context=#go;p="
		tags += strings.Repeat("x", tagBytes-2-len(tags))
		msg, err := irc.ParseLine("@" + tags + " :bot!b@h PRIVMSG AlteredParadox :" + text)
		if err != nil {
			t.Fatal(err)
		}
		conn.ch <- irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: msg, Time: time.Now()}
		ev := decode[EventData](t, recv(t, s, "event"))
		if ev.Buffer != buffer || len(ev.Raw) > store.MaxMessageBytes {
			t.Fatalf("%s: pushed to %q with %d bytes of line, want it in %q", msgid, ev.Buffer, len(ev.Raw), buffer)
		}
		row, found, err := h.store.MessageByMsgID(ctx, "libera", msgid)
		if err != nil || !found || row.Target != buffer {
			t.Fatalf("%s: stored row: found %v in %q, err %v", msgid, found, row.Target, err)
		}
		return row
	}
	// redact sends the private REDACT of a message and expects it to be
	// applied in buffer.
	redact := func(msgid, buffer string) {
		t.Helper()
		conn.ch <- irc.Event{Network: "libera", Kind: irc.EventMessage, Time: time.Now(),
			Msg: ircv4.MustParseMessage(":bot!b@h REDACT AlteredParadox " + msgid + " :oops")}
		if rd := decode[RedactData](t, recv(t, s, "redact")); rd.Buffer != buffer || rd.MsgID != msgid {
			t.Errorf("%s: redaction pushed for %q in %q, want it in %q", msgid, rd.MsgID, rd.Buffer, buffer)
		}
		if row, _, err := h.store.MessageByMsgID(ctx, "libera", msgid); err != nil || !row.Redacted {
			t.Errorf("%s: stored row redacted = %v (err %v)", msgid, row.Redacted, err)
		}
	}

	row := feed("long1", 12000, strings.Repeat("word ", 2000), "#go")
	back, err := irc.ParseLine(row.Raw)
	if err != nil {
		t.Fatalf("the stored line does not parse: %v", err)
	}
	if back.Command != "PRIVMSG" || back.Tags["msgid"] != "long1" || !strings.HasPrefix(back.Trailing(), "word word") {
		t.Errorf("stored as %s with msgid %q and text %.20q", back.Command, back.Tags["msgid"], back.Trailing())
	}
	if !h.eventDataFor(row).Private {
		t.Error("the stored row is not marked private")
	}
	redact("long1", "#go")

	// Tags that fill the limit by themselves: filed with the sender.
	row = feed("long2", store.MaxMessageBytes-1, "the answer", "bot")
	if back, err = irc.ParseLine(row.Raw); err != nil {
		t.Fatalf("the stored line does not parse: %v", err)
	}
	if back.Command != "PRIVMSG" || back.Trailing() != "the answer" {
		t.Errorf("stored as %s with text %q", back.Command, back.Trailing())
	}
	redact("long2", "bot")

	cut := store.Message{Network: "libera", Target: "#go", Command: "NOTICE", Sender: "bot", MsgID: "old1",
		Raw: "@msgid=old1;+channel-context=#go;time=2016-12-31T23:59:60.419Z "}
	if h.eventDataFor(cut).Private {
		t.Error("a row that does not parse was marked private")
	}
	if _, err := h.store.Append(ctx, "libera", "#go", cut); err != nil {
		t.Fatal(err)
	}
	conn.ch <- irc.Event{Network: "libera", Kind: irc.EventMessage, Time: time.Now(),
		Msg: ircv4.MustParseMessage(":bot!b@h REDACT AlteredParadox old1 :oops")}
	expectSilence(t, s)
}
