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
)

// +channel-context: a private PRIVMSG/NOTICE naming the channel it belongs
// to is filed there — but only when the tag is on a private message, names
// a channel we are in, and (roster known) comes from a member of it.
func TestChannelContextRouting(t *testing.T) {
	inGo := map[string][]irc.Member{
		"#go":    {{Nick: "AlteredParadox"}, {Nick: "Bot"}, {Nick: "alice"}},
		"#lazy":  {{Nick: "AlteredParadox"}}, // roster not fetched yet
		"#other": {{Nick: "AlteredParadox"}, {Nick: "alice"}},
	}
	c := &fakeConn{name: "libera", nick: "AlteredParadox", chans: inGo}
	cases := []struct {
		name, line string
		want       string // "" = tag not honoured
	}{
		{"bot notice in context", "@+channel-context=#go :bot!b@h NOTICE AlteredParadox :I'm helping.", "#go"},
		{"privmsg in context", "@+channel-context=#go :bot!b@h PRIVMSG AlteredParadox :hi", "#go"},
		{"pre-ratification tag name", "@+draft/channel-context=#go :bot!b@h NOTICE AlteredParadox :hi", "#go"},
		{"roster not fetched: accepted", "@+channel-context=#lazy :bot!b@h NOTICE AlteredParadox :hi", "#lazy"},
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
