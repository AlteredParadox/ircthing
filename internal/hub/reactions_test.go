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
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"ircthing/internal/irc"
	"ircthing/internal/store"

	ircv4 "gopkg.in/irc.v4"
)

type reactHarness struct {
	t    *testing.T
	h    *Hub
	conn *fakeConn
	s    *Session
	ctx  context.Context
}

// newReactHarness: a hub with "#go" holding message m1 from bob and a query
// "alice" holding q1 from alice.
func newReactHarness(t *testing.T, caps map[string]bool) *reactHarness {
	t.Helper()
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event, 16), name: "libera", nick: "AlteredParadox", caps: caps}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	seed := func(buffer, msgid, sender string) {
		if _, err := h.store.Append(ctx, "libera", buffer, store.Message{
			Time: time.UnixMilli(1000), MsgID: msgid, Sender: sender, Command: "PRIVMSG", Raw: ":" + sender + "!u@h PRIVMSG x :hi",
		}); err != nil {
			t.Fatal(err)
		}
	}
	seed("#go", "m1", "bob")
	seed("alice", "q1", "alice")
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	t.Cleanup(s.Close)
	return &reactHarness{t: t, h: h, conn: conn, s: s, ctx: ctx}
}

func (rh *reactHarness) feed(lines ...string) {
	for _, l := range lines {
		rh.conn.ch <- irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(l), Time: time.Now()}
	}
}

func (rh *reactHarness) stored(buffer, msgid string) []store.Reaction {
	rh.t.Helper()
	got, err := rh.h.store.ReactionsFor(rh.ctx, "libera", buffer, []string{msgid})
	if err != nil {
		rh.t.Fatal(err)
	}
	return got[msgid]
}

// A TAGMSG with +draft/react and +reply attaches a reaction to the named
// message and is announced; +draft/unreact withdraws it. Malformed ones
// (both tags, no +reply, unknown parent) do nothing.
func TestReactionsLive(t *testing.T) {
	rh := newReactHarness(t, nil)

	rh.feed("@+reply=m1;+draft/react=👍 :alice!u@h TAGMSG #go")
	push := decode[ReactionPush](t, recv(t, rh.s, "reaction"))
	if push != (ReactionPush{Network: "libera", Buffer: "#go", MsgID: "m1", Nick: "alice", Reaction: "👍", Casemapping: "rfc1459"}) {
		t.Fatalf("push = %+v", push)
	}
	// The pre-ratification reply tag name works too; a repeat is a no-op.
	rh.feed(
		"@+draft/reply=m1;+draft/react=👍 :carol!u@h TAGMSG #go",
		"@+reply=m1;+draft/react=👍 :carol!u@h TAGMSG #go",
	)
	if push := decode[ReactionPush](t, recv(t, rh.s, "reaction")); push.Nick != "carol" {
		t.Fatalf("second push = %+v", push)
	}
	rh.feed(
		"@+reply=m1;+draft/react=a;+draft/unreact=a :dave!u@h TAGMSG #go", // both tags
		"@+draft/react=a :dave!u@h TAGMSG #go",                            // no +reply
		"@+reply=nope;+draft/react=a :dave!u@h TAGMSG #go",                // unknown parent
		"@+reply=m1;+draft/unreact=👍 :alice!u@h TAGMSG #go",
	)
	if push := decode[ReactionPush](t, recv(t, rh.s, "reaction")); push.Nick != "alice" || !push.Removed {
		t.Fatalf("after the malformed ones: push = %+v, want alice's removal", push)
	}
	want := []store.Reaction{{Reaction: "👍", Senders: []string{"carol"}}}
	if got := rh.stored("#go", "m1"); !reflect.DeepEqual(got, want) {
		t.Fatalf("stored = %+v, want %+v", got, want)
	}
	// A TAGMSG reaction is never a line of scrollback.
	if msgs, _ := rh.h.store.Latest(rh.ctx, "libera", "#go", 10); len(msgs) != 1 {
		t.Fatalf("#go holds %d rows, want only the seeded message", len(msgs))
	}
}

// A reaction on a PRIVMSG with a body is both a message and a reaction; a
// reaction in a direct conversation lands in that query; a replayed one is
// stored without a live push.
func TestReactionsRouting(t *testing.T) {
	rh := newReactHarness(t, nil)

	rh.feed("@msgid=m2;+reply=m1;+draft/react=lol :alice!u@h PRIVMSG #go :lol")
	recv(t, rh.s, "reaction")
	if ev := decode[EventData](t, recv(t, rh.s, "event")); ev.MsgID != "m2" || ev.Buffer != "#go" {
		t.Fatalf("the message itself: %+v", ev)
	}

	rh.feed("@+reply=q1;+draft/react=👀 :alice!u@h TAGMSG AlteredParadox")
	if push := decode[ReactionPush](t, recv(t, rh.s, "reaction")); push.Buffer != "alice" || push.MsgID != "q1" {
		t.Fatalf("direct-message reaction: %+v, want buffer alice", push)
	}

	rh.feed(
		":srv BATCH +r1 chathistory #go",
		"@batch=r1;time=2026-07-15T00:00:01.000Z;+reply=m1;+draft/react=🎉 :erin!u@h TAGMSG #go",
		":srv BATCH -r1",
	)
	recv(t, rh.s, "history_changed") // a "reaction" push before it would fail recv
	got := rh.stored("#go", "m1")
	if len(got) != 2 || got[0].Reaction != "🎉" || got[0].Senders[0] != "erin" {
		t.Fatalf("after replay: stored = %+v, want erin's 🎉 (older timestamp first) and alice's lol", got)
	}
}

// History pages carry the reactions of their messages.
func TestHistoryPageCarriesReactions(t *testing.T) {
	rh := newReactHarness(t, nil)
	rh.feed("@+reply=m1;+draft/react=👍 :alice!u@h TAGMSG #go", "@+reply=m1;+draft/react=👍 :carol!u@h TAGMSG #go")
	recv(t, rh.s, "reaction")
	recv(t, rh.s, "reaction")
	rh.s.Handle(rh.ctx, request(t, "get_history", 1, HistoryReq{Network: "libera", Buffer: "#go"}))
	page := decode[HistoryData](t, recv(t, rh.s, "history"))
	want := []ReactionData{{Reaction: "👍", Nicks: []string{"alice", "carol"}}}
	if len(page.Messages) != 1 || !reflect.DeepEqual(page.Messages[0].Reactions, want) {
		t.Fatalf("page = %+v, want m1 with %+v", page.Messages, want)
	}
}

// "react" sends a TAGMSG with +reply and the react (or unreact) tag. With
// echo-message the server's echo does the recording; without, it is
// recorded and announced here.
func TestReactRequest(t *testing.T) {
	rh := newReactHarness(t, map[string]bool{"message-tags": true})
	rh.s.Handle(rh.ctx, request(t, "react", 1, ReactReq{Network: "libera", Buffer: "#go", MsgID: "m1", Reaction: "👍"}))
	if push := decode[ReactionPush](t, recv(t, rh.s, "reaction")); push.Nick != "AlteredParadox" || push.Removed {
		t.Fatalf("local push = %+v", push)
	}
	recv(t, rh.s, "ok")
	sent := rh.conn.sentMsgs()
	if len(sent) != 1 || sent[0].Command != "TAGMSG" || sent[0].Param(0) != "#go" ||
		sent[0].Tags["+reply"] != "m1" || sent[0].Tags["+draft/react"] != "👍" {
		t.Fatalf("sent = %v", sent)
	}
	rh.s.Handle(rh.ctx, request(t, "react", 2, ReactReq{Network: "libera", Buffer: "#go", MsgID: "m1", Reaction: "👍", Remove: true}))
	if push := decode[ReactionPush](t, recv(t, rh.s, "reaction")); !push.Removed {
		t.Fatalf("removal push = %+v", push)
	}
	recv(t, rh.s, "ok")
	if sent := rh.conn.sentMsgs(); sent[1].Tags["+draft/unreact"] != "👍" || sent[1].Tags["+draft/react"] != "" {
		t.Fatalf("unreact sent = %v", sent[1])
	}

	// With echo-message nothing is recorded until the echo comes back.
	echo := newReactHarness(t, map[string]bool{"message-tags": true, "echo-message": true})
	echo.s.Handle(echo.ctx, request(t, "react", 1, ReactReq{Network: "libera", Buffer: "#go", MsgID: "m1", Reaction: "👍"}))
	recv(t, echo.s, "ok")
	if got := echo.stored("#go", "m1"); len(got) != 0 {
		t.Fatalf("recorded before the echo: %+v", got)
	}
}

func TestReactRequestRefused(t *testing.T) {
	cases := []struct {
		name string
		caps map[string]bool
		deny string
		req  ReactReq
		code string
	}{
		{"no message-tags", nil, "", ReactReq{Network: "libera", Buffer: "#go", MsgID: "m1", Reaction: "👍"}, "unsupported"},
		{"react tag denied", map[string]bool{"message-tags": true}, "draft/react", ReactReq{Network: "libera", Buffer: "#go", MsgID: "m1", Reaction: "👍"}, "unsupported"},
		{"reply tag denied", map[string]bool{"message-tags": true}, "reply", ReactReq{Network: "libera", Buffer: "#go", MsgID: "m1", Reaction: "👍"}, "unsupported"},
		{"server buffer", map[string]bool{"message-tags": true}, "", ReactReq{Network: "libera", Buffer: "*", MsgID: "m1", Reaction: "👍"}, "bad_request"},
		{"empty reaction", map[string]bool{"message-tags": true}, "", ReactReq{Network: "libera", Buffer: "#go", MsgID: "m1", Reaction: " "}, "bad_request"},
		{"msgid with a space", map[string]bool{"message-tags": true}, "", ReactReq{Network: "libera", Buffer: "#go", MsgID: "m 1", Reaction: "👍"}, "bad_request"},
	}
	for _, tc := range cases {
		rh := newReactHarness(t, tc.caps)
		if tc.deny != "" {
			rh.conn.denyTags = map[string]bool{tc.deny: true}
		}
		rh.s.Handle(rh.ctx, request(t, "react", 1, tc.req))
		if got := decode[ErrorData](t, recv(t, rh.s, "error")); got.Code != tc.code {
			t.Fatalf("%s: error code = %q, want %q", tc.name, got.Code, tc.code)
		}
		if sent := rh.conn.sentMsgs(); len(sent) != 0 {
			t.Fatalf("%s: sent %v", tc.name, sent)
		}
	}
}

// A reaction withdrawn live stays withdrawn when history is replayed
// afterwards and the replayed page holds only the older "react".
func TestReactionsReplayDoesNotUndoAWithdrawal(t *testing.T) {
	rh := newReactHarness(t, nil)
	rh.feed(
		"@time=2026-07-15T00:00:10.000Z;+reply=m1;+draft/react=👍 :alice!u@h TAGMSG #go",
		"@time=2026-07-15T00:00:20.000Z;+reply=m1;+draft/unreact=👍 :alice!u@h TAGMSG #go",
	)
	recv(t, rh.s, "reaction")
	if push := decode[ReactionPush](t, recv(t, rh.s, "reaction")); !push.Removed {
		t.Fatalf("second push = %+v, want the withdrawal", push)
	}
	rh.feed(
		":srv BATCH +r1 chathistory #go",
		"@batch=r1;time=2026-07-15T00:00:10.000Z;+reply=m1;+draft/react=👍 :alice!u@h TAGMSG #go",
		":srv BATCH -r1",
	)
	recv(t, rh.s, "history_changed")
	if got := rh.stored("#go", "m1"); len(got) != 0 {
		t.Fatalf("after the replay: %+v, want the reaction still withdrawn", got)
	}
}

// A history page is bounded by what it weighs WITH its reactions: a page of
// heavily reacted messages is cut short (keeping the newest), not sent
// oversized.
func TestHistoryPayloadBoundCountsReactions(t *testing.T) {
	const n = 40
	var msgs []store.Message
	reactions := make(map[string][]store.Reaction)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("m%02d", i)
		msgs = append(msgs, store.Message{ID: int64(i + 1), Network: "libera", Target: "#go", Time: time.UnixMilli(int64(1000 + i)), MsgID: id, Sender: "bob", Command: "PRIVMSG", Raw: ":bob!u@h PRIVMSG #go :hi"})
		var senders []string
		for j := 0; j < 64; j++ {
			senders = append(senders, strings.Repeat("n", 120)+fmt.Sprintf("%02d%02d", i, j))
		}
		// 64 distinct reactions, each from 64 long nicks: ~0.5 MiB a message.
		for j := 0; j < 64; j++ {
			reactions[id] = append(reactions[id], store.Reaction{Reaction: fmt.Sprintf("r%02d", j), Senders: senders})
		}
	}
	bare := boundedHistoryPage("libera", "#go", msgs, n, historyBackward, nil, nil)
	if len(bare.Messages) != n {
		t.Fatalf("without reactions the page holds %d messages, want all %d", len(bare.Messages), n)
	}
	page := boundedHistoryPage("libera", "#go", msgs, n, historyBackward, nil, reactions)
	enc, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	if len(enc) > maxHistoryPayloadBytes+4096 {
		t.Fatalf("page with reactions encodes to %d bytes, over the %d bound", len(enc), maxHistoryPayloadBytes)
	}
	if len(page.Messages) >= n || !page.HasMore {
		t.Fatalf("page kept %d of %d messages (has_more=%v), want it cut short", len(page.Messages), n, page.HasMore)
	}
	if k := len(page.Messages); k > 0 && page.Messages[k-1].MsgID != fmt.Sprintf("m%02d", n-1) {
		t.Fatalf("a backward page must keep the NEWEST messages; last is %q", page.Messages[k-1].MsgID)
	}
}

func TestCasemappingOf(t *testing.T) {
	strict := func(s string) string {
		return strings.NewReplacer("[", "{", "]", "}", "\\", "|").Replace(strings.ToLower(s))
	}
	for name, fold := range map[string]func(string) string{
		"ascii": strings.ToLower, "rfc1459": foldRFC1459, "rfc1459-strict": strict,
	} {
		if got := casemappingOf(fold); got != name {
			t.Errorf("casemappingOf(%s fold) = %q", name, got)
		}
	}
}

// A reaction's stored change and its push are one step, ordered with every
// other buffer mutation: while another writer is in the middle of its own
// (bufferMutationMu held), neither a browser's reaction on a network
// without echo-message nor one arriving from IRC is stored or published.
// Otherwise two changes could be stored in one order and announced in the
// other, leaving every browser on the older state.
func TestReactionChangeAndPushAreOneStep(t *testing.T) {
	rh := newReactHarness(t, map[string]bool{"message-tags": true})
	rh.h.bufferMutationMu.Lock()
	done := make(chan struct{})
	go func() {
		rh.s.Handle(rh.ctx, request(t, "react", 1, ReactReq{Network: "libera", Buffer: "#go", MsgID: "m1", Reaction: "👍"}))
		close(done)
	}()
	rh.feed("@+draft/react=🎉;+reply=m1 :alice!u@h TAGMSG #go")
	select {
	case <-done:
		t.Fatal("a reaction was recorded while another mutation held the lock")
	case <-time.After(50 * time.Millisecond):
	}
	if got := rh.stored("#go", "m1"); len(got) != 0 {
		t.Fatalf("stored while locked out: %+v", got)
	}
	expectSilence(t, rh.s)
	rh.h.bufferMutationMu.Unlock()
	<-done
	seen := map[string]bool{}
	for len(seen) < 2 {
		seen[decode[ReactionPush](t, recv(t, rh.s, "reaction", "ok")).Reaction] = true
	}
	if got := rh.stored("#go", "m1"); len(got) != 2 {
		t.Fatalf("stored = %+v, want both reactions", got)
	}
}
