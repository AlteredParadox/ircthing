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
	"strings"
	"testing"
	"time"

	"ircthing/internal/irc"
	"ircthing/internal/netconf"
	"ircthing/internal/store"

	ircv4 "gopkg.in/irc.v4"
)

func renameHarness(t *testing.T) (*Hub, *fakeConn, *Session, context.Context, func(lines ...string)) {
	t.Helper()
	h := newTestHub(t)
	// We are in #here (and nowhere else) as far as the connection knows.
	conn := &fakeConn{
		ch: make(chan irc.Event, 16), name: "libera", nick: "AlteredParadox",
		chans: map[string][]irc.Member{"#here": {{Nick: "AlteredParadox"}}},
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	for i, id := range []string{"a", "b"} {
		if _, err := h.store.Append(ctx, "libera", "#boaring", store.Message{
			Time: time.UnixMilli(int64(1000 * (i + 1))), MsgID: id, Sender: "bob", Command: "PRIVMSG", Raw: ":bob!u@h PRIVMSG #boaring :" + id,
		}); err != nil {
			t.Fatal(err)
		}
	}
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	t.Cleanup(s.Close)
	feed := func(lines ...string) {
		for _, l := range lines {
			conn.ch <- irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(l), Time: time.Now()}
		}
	}
	return h, conn, s, ctx, feed
}

// A RENAME moves the stored buffer to the channel's new name, tells clients
// to re-key, and leaves a line in the scrollback saying so.
func TestChannelRenameMovesTheBuffer(t *testing.T) {
	h, _, s, ctx, feed := renameHarness(t)
	feed(":op!u@h RENAME #BOARING #boring :Typo fix")

	if got := decode[BufferRenamedData](t, recv(t, s, "buffer_renamed")); got != (BufferRenamedData{Network: "libera", From: "#boaring", To: "#boring"}) {
		t.Fatalf("buffer_renamed = %+v", got)
	}
	ev := decode[EventData](t, recv(t, s, "event"))
	if ev.Command != "RENAME" || ev.Buffer != "#boring" || ev.Sender != "op" {
		t.Fatalf("scrollback line = %+v", ev)
	}
	msgs, err := h.store.Latest(ctx, "libera", "#boring", 10)
	if err != nil || len(msgs) != 3 || msgs[0].MsgID != "a" || msgs[2].Command != "RENAME" {
		t.Fatalf("#boring holds %+v (err %v), want a, b and the RENAME line", msgs, err)
	}
	if old, _ := h.store.Latest(ctx, "libera", "#boaring", 10); len(old) != 0 {
		t.Fatalf("the old name still holds %+v", old)
	}

	// A case-only rename announces the respelling too.
	feed(":op!u@h RENAME #boring #Boring :")
	if got := decode[BufferRenamedData](t, recv(t, s, "buffer_renamed")); got.From != "#boring" || got.To != "#Boring" {
		t.Fatalf("case-only buffer_renamed = %+v", got)
	}
	recv(t, s, "event")
}

// Ignored: a replayed RENAME (history, not a rename happening now), and
// names that are not channels or could not be stored.
func TestChannelRenameIgnored(t *testing.T) {
	h, _, s, ctx, feed := renameHarness(t)
	feed(
		":srv BATCH +r1 chathistory #boaring",
		"@batch=r1;time=2026-07-15T00:00:01.000Z :op!u@h RENAME #boaring #elsewhere :old news",
		":srv BATCH -r1",
	)
	recv(t, s, "history_changed")
	feed(
		":op!u@h RENAME #boaring notachannel :x",
		":op!u@h RENAME #boaring #a,#b :x",
		":op!u@h RENAME #boaring",
	)
	expectSilence(t, s)
	if msgs, _ := h.store.Latest(ctx, "libera", "#boaring", 10); len(msgs) != 2 {
		t.Fatalf("#boaring holds %d rows, want the two seeded ones untouched", len(msgs))
	}
}

// FAIL JOIN CHANNEL_RENAMED: the channel we asked for has a new name — join
// that one, unless we are already in it.
func TestChannelRenamedRedirectIsFollowed(t *testing.T) {
	_, conn, s, _, feed := renameHarness(t)
	feed(":srv FAIL JOIN CHANNEL_RENAMED #foo #bar :The channel has been renamed")
	recv(t, s, "server_info")
	deadline := time.Now().Add(5 * time.Second)
	for len(conn.sentMsgs()) == 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if sent := conn.sentMsgs(); len(sent) != 1 || sent[0].String() != "JOIN #bar" {
		t.Fatalf("sent = %v, want JOIN #bar", sent)
	}

	// Already there: nothing more to send. Malformed ones are ignored.
	feed(
		":srv FAIL JOIN CHANNEL_RENAMED #old #here :The channel has been renamed",
		":srv FAIL JOIN CHANNEL_RENAMED #same #SAME :loop",
		":srv FAIL JOIN CHANNEL_RENAMED #foo notachannel :x",
	)
	for i := 0; i < 3; i++ {
		recv(t, s, "server_info")
	}
	if sent := conn.sentMsgs(); len(sent) != 1 {
		t.Fatalf("sent = %v, want nothing beyond the first JOIN", sent)
	}
}

// The stored autojoin list follows a rename — a restart must rejoin the
// channel under the name it has now — and carries the channel's key along,
// in one write. A CHANNEL_RENAMED redirect leaves the old entry alone until
// our JOIN of the new name comes back: a JOIN that never succeeds must not
// leave neither name saved.
func TestChannelRenameUpdatesAutojoin(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()
	raw, err := json.Marshal(netconf.Network{
		Name: "libera", Addr: "irc.test:6697", Nick: "AlteredParadox",
		Channels:    []string{"#boaring", "#other", "#foo"},
		ChannelKeys: map[string]string{"#boaring": "sesame", "#foo": "fookey"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.PutNetworkConfig(ctx, "libera", string(raw)); err != nil {
		t.Fatal(err)
	}
	c := &fakeConn{name: "libera", nick: "AlteredParadox", keys: map[string]string{}}
	stored := func() netconf.Network {
		got, ok, err := h.store.NetworkConfig(ctx, "libera")
		if err != nil || !ok {
			t.Fatalf("read config: ok=%v err=%v", ok, err)
		}
		var parsed netconf.Network
		if err := json.Unmarshal([]byte(got.Config), &parsed); err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	msg := func(line string) irc.Event {
		return irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
	}

	// A rename: the entry is replaced and its stored key moves with it.
	h.applyRename(ctx, c, msg(":op!u@h RENAME #BOARING #boring :Typo fix"))
	nc := stored()
	if got := strings.Join(nc.Channels, ","); got != "#other,#foo,#boring" {
		t.Fatalf("autojoin after RENAME = %q, want #other,#foo,#boring", got)
	}
	if nc.ChannelKeys["#boring"] != "sesame" || nc.ChannelKeys["#boaring"] != "" {
		t.Fatalf("channel keys after RENAME = %v, want the key carried to #boring", nc.ChannelKeys)
	}

	// A redirect: we JOIN the new name — with the key SAVED for the old one,
	// since after a reconnect the connection has no record of the key the
	// automatic rejoin used — and the old entry is still saved.
	h.followRename(ctx, c, msg(":srv FAIL JOIN CHANNEL_RENAMED #foo #bar :The channel has been renamed"))
	if sent := c.sentMsgs(); len(sent) != 1 || sent[0].String() != "JOIN #bar fookey" {
		t.Fatalf("sent = %v, want JOIN #bar fookey", sent)
	}
	if got := strings.Join(stored().Channels, ","); got != "#other,#foo,#boring" {
		t.Fatalf("autojoin right after the redirect = %q, want #foo still saved", got)
	}
	// A key the connection holds for the new name — the one an explicit
	// "/join #foo <key>" was attempted with, moved there by the manager —
	// takes precedence over the saved one.
	c.keys["#bar"] = "explicit"
	h.clearRedirects("libera") // a fresh redirect, not one converging on a pending JOIN
	h.followRename(ctx, c, msg(":srv FAIL JOIN CHANNEL_RENAMED #foo #bar :The channel has been renamed"))
	if sent := c.sentMsgs(); sent[len(sent)-1].String() != "JOIN #bar explicit" {
		t.Fatalf("sent = %v, want the last JOIN to carry the connection's key", sent)
	}
	delete(c.keys, "#bar")
	// The JOIN succeeds: now #foo is replaced by #bar, key and all.
	h.persistAutojoin(ctx, c, msg(":AlteredParadox!u@h JOIN #bar"))
	nc = stored()
	if got := strings.Join(nc.Channels, ","); got != "#other,#boring,#bar" {
		t.Fatalf("autojoin after the confirmed redirect = %q, want #foo replaced by #bar", got)
	}
	if nc.ChannelKeys["#bar"] != "fookey" || nc.ChannelKeys["#foo"] != "" {
		t.Fatalf("channel keys after the confirmed redirect = %v", nc.ChannelKeys)
	}
	// The redirect is used once: a later ordinary JOIN of #bar drops nothing.
	h.persistAutojoin(ctx, c, msg(":AlteredParadox!u@h JOIN #bar"))
	if got := strings.Join(stored().Channels, ","); got != "#other,#boring,#bar" {
		t.Fatalf("autojoin after a second JOIN = %q", got)
	}
}

// A redirect whose JOIN could not be sent, or was never confirmed in time
// (refused: banned, invite-only…), must not linger: a later, unrelated join
// of that channel would be taken for its confirmation and replace the old
// saved channel.
func TestChannelRenameRedirectDoesNotOutliveItsJoin(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()
	raw, err := json.Marshal(netconf.Network{
		Name: "libera", Addr: "irc.test:6697", Nick: "AlteredParadox",
		Channels: []string{"#foo", "#qux"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.PutNetworkConfig(ctx, "libera", string(raw)); err != nil {
		t.Fatal(err)
	}
	channels := func() string {
		got, _, err := h.store.NetworkConfig(ctx, "libera")
		if err != nil {
			t.Fatal(err)
		}
		var parsed netconf.Network
		if err := json.Unmarshal([]byte(got.Config), &parsed); err != nil {
			t.Fatal(err)
		}
		return strings.Join(parsed.Channels, ",")
	}
	msg := func(line string) irc.Event {
		return irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
	}

	// The JOIN cannot be queued: no redirect is left behind.
	c := &fakeConn{name: "libera", nick: "AlteredParadox", keys: map[string]string{}, sendErr: irc.ErrSendQueueFull}
	h.followRename(ctx, c, msg(":srv FAIL JOIN CHANNEL_RENAMED #foo #bar :The channel has been renamed"))
	c.mu.Lock()
	c.sendErr = nil
	c.mu.Unlock()
	h.persistAutojoin(ctx, c, msg(":AlteredParadox!u@h JOIN #bar")) // an ordinary join, later
	if got := channels(); got != "#foo,#qux,#bar" {
		t.Fatalf("autojoin = %q: a join after a redirect that was never sent must not replace #foo", got)
	}

	// The JOIN went out but was never confirmed within the TTL.
	h.followRename(ctx, c, msg(":srv FAIL JOIN CHANNEL_RENAMED #qux #quux :The channel has been renamed"))
	h.mu.Lock()
	r := h.renameRedirects["libera"]["#quux"]
	r.at = r.at.Add(-renameRedirectTTL - time.Second)
	h.renameRedirects["libera"]["#quux"] = r
	h.mu.Unlock()
	h.persistAutojoin(ctx, c, msg(":AlteredParadox!u@h JOIN #quux"))
	if got := channels(); got != "#foo,#qux,#bar,#quux" {
		t.Fatalf("autojoin = %q: a join after an expired redirect must not replace #qux", got)
	}
}

// Two more ways a redirect must still fix the saved autojoin list: the
// destination is already joined (so no JOIN will come back to confirm it),
// and a chain of redirects (the entry to replace is the original one, not
// the middle name that was never saved).
func TestChannelRenameRedirectEdgeCases(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()
	raw, err := json.Marshal(netconf.Network{
		Name: "libera", Addr: "irc.test:6697", Nick: "AlteredParadox",
		Channels: []string{"#old", "#new", "#first"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.PutNetworkConfig(ctx, "libera", string(raw)); err != nil {
		t.Fatal(err)
	}
	channels := func() string {
		got, _, err := h.store.NetworkConfig(ctx, "libera")
		if err != nil {
			t.Fatal(err)
		}
		var parsed netconf.Network
		if err := json.Unmarshal([]byte(got.Config), &parsed); err != nil {
			t.Fatal(err)
		}
		return strings.Join(parsed.Channels, ",")
	}
	msg := func(line string) irc.Event {
		return irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
	}

	// #new is already joined when #old's redirect arrives.
	c := &fakeConn{name: "libera", nick: "AlteredParadox", keys: map[string]string{},
		chans: map[string][]irc.Member{"#new": {{Nick: "AlteredParadox"}}}}
	h.followRename(ctx, c, msg(":srv FAIL JOIN CHANNEL_RENAMED #old #new :The channel has been renamed"))
	if sent := c.sentMsgs(); len(sent) != 0 {
		t.Fatalf("sent %v for a destination we are already in", sent)
	}
	if got := channels(); got != "#new,#first" {
		t.Fatalf("autojoin = %q, want #old gone at once (no JOIN will confirm it)", got)
	}

	// #first -> #middle -> #last before any JOIN succeeds.
	h.followRename(ctx, c, msg(":srv FAIL JOIN CHANNEL_RENAMED #first #middle :renamed"))
	h.followRename(ctx, c, msg(":srv FAIL JOIN CHANNEL_RENAMED #middle #last :renamed again"))
	h.persistAutojoin(ctx, c, msg(":AlteredParadox!u@h JOIN #last"))
	if got := channels(); got != "#new,#last" {
		t.Fatalf("autojoin after a chained redirect = %q, want #first replaced by #last", got)
	}

	// A malformed redirect moves nothing, here as in the manager.
	before := channels()
	for _, line := range []string{
		":srv FAIL JOIN CHANNEL_RENAMED #new #x", // no description: four parameters
		":srv FAIL JOIN CHANNEL_RENAMED #new notachannel :x",
		":srv FAIL JOIN CHANNEL_RENAMED #new #NEW :same channel",
	} {
		h.followRename(ctx, c, msg(line))
	}
	if got := channels(); got != before || len(c.sentMsgs()) != 2 {
		t.Fatalf("malformed redirects changed something: autojoin %q, sent %v", got, c.sentMsgs())
	}
}

// Two saved names that redirect to the same channel, and a chain whose
// middle name is saved as well: all of them leave the saved list when the
// JOIN is confirmed, so parting the channel is not undone at the next start
// by a leftover old name. A muted channel stays muted under its new name.
func TestChannelRenameAliasesAndMute(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()
	raw, err := json.Marshal(netconf.Network{
		Name: "libera", Addr: "irc.test:6697", Nick: "AlteredParadox",
		Channels: []string{"#alias1", "#alias2", "#first", "#middle", "#other"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.PutNetworkConfig(ctx, "libera", string(raw)); err != nil {
		t.Fatal(err)
	}
	channels := func() string {
		got, _, err := h.store.NetworkConfig(ctx, "libera")
		if err != nil {
			t.Fatal(err)
		}
		var parsed netconf.Network
		if err := json.Unmarshal([]byte(got.Config), &parsed); err != nil {
			t.Fatal(err)
		}
		return strings.Join(parsed.Channels, ",")
	}
	msg := func(line string) irc.Event {
		return irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
	}
	c := &fakeConn{name: "libera", nick: "AlteredParadox", keys: map[string]string{}}

	h.followRename(ctx, c, msg(":srv FAIL JOIN CHANNEL_RENAMED #alias1 #real :renamed"))
	// The second alias converges on a destination whose JOIN is already
	// pending: no second JOIN — and none that could fail and take the first
	// one's record with it (the send queue is full from here on).
	c.mu.Lock()
	c.sendErr = irc.ErrSendQueueFull
	c.mu.Unlock()
	h.followRename(ctx, c, msg(":srv FAIL JOIN CHANNEL_RENAMED #alias2 #real :renamed"))
	c.mu.Lock()
	c.sendErr = nil
	c.mu.Unlock()
	if sent := c.sentMsgs(); len(sent) != 1 || sent[0].String() != "JOIN #real" {
		t.Fatalf("sent = %v, want the one JOIN #real", sent)
	}
	h.persistAutojoin(ctx, c, msg(":AlteredParadox!u@h JOIN #real"))
	if got := channels(); got != "#first,#middle,#other,#real" {
		t.Fatalf("autojoin after two aliases converged = %q, want both gone and #real saved", got)
	}
	h.followRename(ctx, c, msg(":srv FAIL JOIN CHANNEL_RENAMED #first #middle :renamed"))
	h.followRename(ctx, c, msg(":srv FAIL JOIN CHANNEL_RENAMED #middle #last :renamed again"))
	h.persistAutojoin(ctx, c, msg(":AlteredParadox!u@h JOIN #last"))
	if got := channels(); got != "#other,#real,#last" {
		t.Fatalf("autojoin after a chain with a saved middle name = %q, want #first and #middle both gone", got)
	}
	// Parting then leaves nothing that would reopen either channel.
	h.persistAutojoin(ctx, c, msg(":AlteredParadox!u@h PART #real"))
	h.persistAutojoin(ctx, c, msg(":AlteredParadox!u@h PART #last"))
	if got := channels(); got != "#other" {
		t.Fatalf("autojoin after parting = %q, want only #other", got)
	}

	// The mute follows a rename.
	blob, _ := json.Marshal(FiltersData{Ignores: map[string][]string{}, Mutes: []string{"libera\n#quiet", "libera\n#else"}})
	if err := h.store.SetSetting(ctx, filtersKey, string(blob)); err != nil {
		t.Fatal(err)
	}
	h.renameMute(ctx, "libera", "#quiet", "#hush")
	h.renameMute(ctx, "libera", "#never-muted", "#x") // nothing to move
	v, _ := h.store.Setting(ctx, filtersKey)
	var d FiltersData
	if err := json.Unmarshal([]byte(v), &d); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(d.Mutes, ","); got != "libera\n#else,libera\n#hush" {
		t.Fatalf("mutes after the rename = %q, want #quiet's mute under #hush", got)
	}
}

// A channel renamed while we were offline: no RENAME ever reached us, only
// the redirect when we tried to rejoin. Once that JOIN is confirmed (or at
// once, if we are already in the new channel) what is stored under the old
// name must follow — scrollback, read marker, mute — as for a live rename.
func TestOfflineRenameMovesTheStoredBuffer(t *testing.T) {
	for _, alreadyJoined := range []bool{false, true} {
		h := newTestHub(t)
		ctx := context.Background()
		raw, err := json.Marshal(netconf.Network{Name: "libera", Addr: "irc.test:6697", Nick: "AlteredParadox", Channels: []string{"#old"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.store.PutNetworkConfig(ctx, "libera", string(raw)); err != nil {
			t.Fatal(err)
		}
		if _, err := h.store.Append(ctx, "libera", "#old", store.Message{
			Time: time.UnixMilli(1000), MsgID: "m1", Sender: "bob", Command: "PRIVMSG", Raw: ":bob!u@h PRIVMSG #old :before the rename",
		}); err != nil {
			t.Fatal(err)
		}
		if err := h.store.SetReadMarker(ctx, "libera", "#old", time.UnixMilli(1000)); err != nil {
			t.Fatal(err)
		}
		blob, _ := json.Marshal(FiltersData{Ignores: map[string][]string{}, Mutes: []string{"libera\n#old"}})
		if err := h.store.SetSetting(ctx, filtersKey, string(blob)); err != nil {
			t.Fatal(err)
		}
		s := h.NewSession()
		defer s.Close()
		c := &fakeConn{name: "libera", nick: "AlteredParadox", keys: map[string]string{}}
		if alreadyJoined {
			c.chans = map[string][]irc.Member{"#new": {{Nick: "AlteredParadox"}}}
		}
		msg := func(line string) irc.Event {
			return irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
		}
		h.followRename(ctx, c, msg(":srv FAIL JOIN CHANNEL_RENAMED #old #new :The channel has been renamed"))
		if !alreadyJoined {
			if msgs, _ := h.store.Latest(ctx, "libera", "#new", 10); len(msgs) != 0 {
				t.Fatal("the buffer moved before the redirected JOIN was confirmed")
			}
			h.confirmJoin(ctx, c, msg(":AlteredParadox!u@h JOIN #new"))
		}
		moved := decode[BufferRenamedData](t, recv(t, s, "buffer_renamed", "filters"))
		if moved.From != "#old" || moved.To != "#new" {
			t.Fatalf("alreadyJoined=%v: buffer_renamed = %+v", alreadyJoined, moved)
		}
		msgs, err := h.store.Latest(ctx, "libera", "#new", 10)
		if err != nil || len(msgs) != 1 || msgs[0].MsgID != "m1" {
			t.Fatalf("alreadyJoined=%v: #new holds %+v (err %v), want the old scrollback", alreadyJoined, msgs, err)
		}
		if _, exists, _ := h.store.FindBuffer(ctx, "libera", "#old", strings.ToLower); exists {
			t.Fatalf("alreadyJoined=%v: the old buffer is still there", alreadyJoined)
		}
		v, _ := h.store.Setting(ctx, filtersKey)
		if !strings.Contains(v, "#new") || strings.Contains(v, "#old") {
			t.Fatalf("alreadyJoined=%v: mutes = %s, want the mute under #new", alreadyJoined, v)
		}
	}
}

// The redirect's JOIN also starts the channel's history resume, and the
// cursor for that is the newest message stored for the channel. The old
// scrollback must already be under the new name when the cursor is chosen:
// otherwise nothing is found there, only the latest page is fetched, and
// whatever else was missed while offline is a gap.
func TestOfflineRenameResumesHistoryFromTheOldScrollback(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()
	raw, err := json.Marshal(netconf.Network{Name: "libera", Addr: "irc.test:6697", Nick: "AlteredParadox", Channels: []string{"#old"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.PutNetworkConfig(ctx, "libera", string(raw)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.Append(ctx, "libera", "#old", store.Message{
		Time: time.UnixMilli(1000), MsgID: "m1", Sender: "bob", Command: "PRIVMSG", Raw: ":bob!u@h PRIVMSG #old :before the rename",
	}); err != nil {
		t.Fatal(err)
	}
	c := &fakeConn{name: "libera", nick: "AlteredParadox", keys: map[string]string{}, caps: map[string]bool{"draft/chathistory": true}}
	msg := func(line string) irc.Event {
		return irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
	}
	h.followRename(ctx, c, msg(":srv FAIL JOIN CHANNEL_RENAMED #old #new :The channel has been renamed"))
	h.liveHints(ctx, c, msg(":AlteredParadox!u@h JOIN #new"))
	if got := c.histReqs(); len(got) != 1 || got[0] != "#new@1000@m1" {
		t.Fatalf("history requests = %v (other: %v), want a resume after the old scrollback's last message", got, c.histOtherReqs())
	}
}

// The stored buffer follows a confirmed redirect even when the saved
// autojoin list cannot be written at that moment (another network is being
// saved or deleted, and the write is best-effort so as not to deadlock with
// it). The saved list keeps the old name; the next connect is redirected
// again.
func TestRedirectMovesTheBufferWhileNetworksAreBeingEdited(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()
	raw, err := json.Marshal(netconf.Network{Name: "libera", Addr: "irc.test:6697", Nick: "AlteredParadox", Channels: []string{"#old"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.PutNetworkConfig(ctx, "libera", string(raw)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.Append(ctx, "libera", "#old", store.Message{
		Time: time.UnixMilli(1000), MsgID: "m1", Sender: "bob", Command: "PRIVMSG", Raw: ":bob!u@h PRIVMSG #old :before the rename",
	}); err != nil {
		t.Fatal(err)
	}
	c := &fakeConn{name: "libera", nick: "AlteredParadox", keys: map[string]string{}, caps: map[string]bool{"draft/chathistory": true}}
	msg := func(line string) irc.Event {
		return irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
	}
	h.followRename(ctx, c, msg(":srv FAIL JOIN CHANNEL_RENAMED #old #new :The channel has been renamed"))
	h.netOps.Lock() // a network edit is in progress
	h.liveHints(ctx, c, msg(":AlteredParadox!u@h JOIN #new"))
	h.netOps.Unlock()
	if got := c.histReqs(); len(got) != 1 || got[0] != "#new@1000@m1" {
		t.Fatalf("history requests = %v, want a resume after the old scrollback's last message", got)
	}
	if _, exists, _ := h.store.FindBuffer(ctx, "libera", "#old", strings.ToLower); exists {
		t.Fatal("the scrollback stayed under the old name")
	}
	saved, _, err := h.store.NetworkConfig(ctx, "libera")
	if err != nil || !strings.Contains(saved.Config, "#old") {
		t.Fatalf("saved network = %q, %v: the list was written while it could not be", saved.Config, err)
	}
}

// A RENAME arrives while a CHATHISTORY batch for the old name is open. The
// rest of that batch belongs under the new name — filed under the old one
// it would recreate the buffer the rename just moved — and so does the
// request for the next page.
func TestRenameDuringAnOpenHistoryBatch(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{
		ch: make(chan irc.Event, 16), name: "libera", nick: "AlteredParadox", pageSize: 2,
		chans: map[string][]irc.Member{"#old": {{Nick: "AlteredParadox"}}},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	defer s.Close()
	h.expectHistory("libera", "#old", histAfter)
	feed := func(lines ...string) {
		for _, line := range lines {
			conn.ch <- irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
		}
	}
	feed(
		":srv BATCH +h1 chathistory #old",
		"@batch=h1;msgid=a;time=2026-07-15T00:00:01.000Z :bob!u@h PRIVMSG #old :one",
		":op!u@h RENAME #old #new :moved", // live, in the middle of the batch
		"@batch=h1;msgid=b;time=2026-07-15T00:00:02.000Z :bob!u@h PRIVMSG #old :two",
		":srv BATCH -h1",
	)
	deadline := time.Now().Add(5 * time.Second)
	for len(conn.histReqs()) == 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := conn.histReqs(); len(got) != 1 || !strings.HasPrefix(got[0], "#new@") {
		t.Fatalf("follow-up history request = %v, want it for #new", got)
	}
	if _, exists, _ := h.store.FindBuffer(ctx, "libera", "#old", strings.ToLower); exists {
		t.Fatal("the rest of the batch recreated the old buffer")
	}
	msgs, err := h.store.Latest(ctx, "libera", "#new", 10)
	if err != nil {
		t.Fatal(err)
	}
	ids := ""
	for _, m := range msgs {
		ids += m.MsgID + ","
	}
	if !strings.Contains(ids, "a,") || !strings.Contains(ids, "b,") {
		t.Fatalf("#new holds %q, want both replayed messages", ids)
	}

	// A REDACT replayed in a batch requested before the rename is retargeted
	// too — before it is applied, or it would miss the message it deletes.
	// (The request is the follow-up page for #new asked for just above.)
	feed(":op!u@h RENAME #new #newer :again") // that request predates this rename
	feed(
		":srv BATCH +h2 chathistory #new",
		"@batch=h2;time=2026-07-15T00:00:03.000Z :bob!u@h REDACT #new a :oops",
		":srv BATCH -h2",
	)
	deadline = time.Now().Add(5 * time.Second)
	redacted := func() bool {
		msgs, _ := h.store.Latest(ctx, "libera", "#newer", 10)
		for _, m := range msgs {
			if m.MsgID == "a" && m.Redacted {
				return true
			}
		}
		return false
	}
	for !redacted() && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if !redacted() {
		t.Fatal("a replayed REDACT in a batch opened under the old name missed the moved message")
	}

	// The old name is free now and taken by a DIFFERENT channel. History
	// requested for it after the rename is that channel's own.
	h.expectHistory("libera", "#old", histLatest) // asked after #old was renamed away
	feed(
		":srv BATCH +h3 chathistory #old",
		"@batch=h3;msgid=other;time=2026-07-15T00:00:09.000Z :carol!u@h PRIVMSG #old :a different channel",
		":srv BATCH -h3",
	)
	deadline = time.Now().Add(5 * time.Second)
	inOld := func() bool {
		msgs, _ := h.store.Latest(ctx, "libera", "#old", 10)
		return len(msgs) == 1 && msgs[0].MsgID == "other"
	}
	for !inOld() && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if !inOld() {
		t.Fatal("history requested for the reused old name was not filed under it")
	}
	for _, name := range []string{"#new", "#newer"} {
		msgs, _ := h.store.Latest(ctx, "libera", name, 20)
		for _, m := range msgs {
			if m.MsgID == "other" {
				t.Fatalf("the reused name's history was mixed into %s", name)
			}
		}
	}
}

// Delayed history follows the channel, not the spelling. History is asked
// for #a; then a DIFFERENT channel, #b, is renamed to #c; then #a is renamed
// to #b. The reply — still named #a — belongs to #b: the earlier rename was
// of the name's previous holder and has nothing to do with it. Replayed
// channel events in that batch (draft/event-playback) go with it too.
func TestDelayedHistoryFollowsTheChannelThroughRenames(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{
		ch: make(chan irc.Event, 16), name: "libera", nick: "AlteredParadox", pageSize: 50,
		chans: map[string][]irc.Member{"#a": {{Nick: "AlteredParadox"}}, "#b": {{Nick: "AlteredParadox"}}, "#keep": {{Nick: "AlteredParadox"}}},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	defer s.Close()
	h.expectHistory("libera", "#a", histAfter)
	h.expectHistory("libera", "#keep", histAfter) // a channel nobody renames
	feed := func(lines ...string) {
		for _, line := range lines {
			conn.ch <- irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
		}
	}
	feed(
		":bob!u@h PRIVMSG #b :the other channel",
		":op!u@h RENAME #b #c :first, the other channel moves",
		":op!u@h RENAME #a #b :then ours takes its old name",
		":srv BATCH +h1 chathistory #a",
		"@batch=h1;msgid=ours;time=2026-07-15T00:00:01.000Z :bob!u@h PRIVMSG #a :from before",
		"@batch=h1;msgid=topic;time=2026-07-15T00:00:02.000Z :bob!u@h TOPIC #a :an old topic",
		":srv BATCH -h1",
		":srv BATCH +h2 chathistory #keep",
		"@batch=h2;msgid=kept;time=2026-07-15T00:00:03.000Z :bob!u@h PRIVMSG #keep :stays put",
		":srv BATCH -h2",
		":bob!u@h PRIVMSG #b :sentinel",
	)
	ids := func(buffer string) string {
		msgs, err := h.store.Latest(ctx, "libera", buffer, 20)
		if err != nil {
			t.Fatal(err)
		}
		out := ""
		for _, m := range msgs {
			out += m.Command + ":" + m.MsgID + ":" + m.Text + ","
		}
		return out
	}
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(ids("#b"), "sentinel") && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	b := ids("#b")
	if !strings.Contains(b, "PRIVMSG:ours:") || !strings.Contains(b, "TOPIC:topic:") {
		t.Fatalf("#b holds %q, want the delayed message and the replayed TOPIC", b)
	}
	if c := ids("#c"); strings.Contains(c, ":ours:") || strings.Contains(c, ":topic:") {
		t.Fatalf("#a's history followed the other channel's rename into #c: %q", c)
	}
	if _, exists, _ := h.store.FindBuffer(ctx, "libera", "#a", strings.ToLower); exists {
		t.Fatal("the delayed batch recreated #a")
	}
	if k := ids("#keep"); !strings.Contains(k, ":kept:") || strings.Contains(b, ":kept:") {
		t.Fatalf("history of a channel that was not renamed moved: #keep %q, #b %q", k, b)
	}
}

// What the connection knows about a channel's OLDER history goes with the
// channel when it is renamed, and what it knew about a previous holder of
// the new name does not apply to it.
func TestRenameCarriesOlderHistoryState(t *testing.T) {
	h := newTestHub(t)
	me := []irc.Member{{Nick: "AlteredParadox"}}
	conn := &fakeConn{
		ch: make(chan irc.Event, 16), name: "libera", nick: "AlteredParadox",
		caps:  map[string]bool{"draft/chathistory": true},
		chans: map[string][]irc.Member{"#deep": me, "#done": me, "#busy": me},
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
	settle := func(text string) { // the lines fed so far have been handled
		t.Helper()
		feed(":bob!u@h PRIVMSG #deep :" + text)
		for {
			if ev := decode[EventData](t, recv(t, s, "event", "buffer_renamed", "history_older", "history_changed", "members_changed", "server_info")); strings.Contains(ev.Raw, text) {
				return
			}
		}
	}
	h.mu.Lock()
	hs := h.histStateLocked("libera")
	hs.beforeDone["#taken"] = true // a previous #taken, read to its start
	hs.beforeDone["#done"] = true  // this channel has nothing older
	hs.beforeBusy["#busy"] = time.Now()
	h.mu.Unlock()
	h.expectHistory("libera", "#busy", histBefore) // the BEFORE that is in flight

	feed(
		":op!u@h RENAME #deep #taken :takes a used name",
		":op!u@h RENAME #done #finished :still has nothing older",
		":op!u@h RENAME #busy #waiting :its BEFORE is still out",
	)
	settle("sentinel-1")
	if more, _ := h.upstreamOlder("libera", "#taken"); !more {
		t.Error("the previous holder's exhausted history switched off older history for the renamed channel")
	}
	if more, _ := h.upstreamOlder("libera", "#finished"); more {
		t.Error("an exhausted channel offers older history again after its rename")
	}
	if more, _ := h.upstreamOlder("libera", "#done"); !more {
		t.Error("the old name kept the exhausted mark for whoever takes it next")
	}
	if _, pending := h.upstreamOlder("libera", "#waiting"); !pending {
		t.Error("the BEFORE in flight was forgotten by the rename")
	}

	// That BEFORE now fails — for the name the channel no longer has. The
	// request is over, and nothing is concluded about the channel.
	feed(":srv FAIL CHATHISTORY INVALID_TARGET BEFORE #busy :Messages could not be retrieved")
	settle("sentinel-2")
	if more, pending := h.upstreamOlder("libera", "#waiting"); !more || pending {
		t.Errorf("after the failed BEFORE: more=%v pending=%v, want the offer open and nothing in flight", more, pending)
	}
	if more, _ := h.upstreamOlder("libera", "#busy"); !more {
		t.Error("the failure marked the old name as exhausted")
	}
}

// Carrying a mute over waits for the settings lock, but not past the end of
// the network's context: an edit of the network holds that lock while it
// waits for the network's event goroutine — the caller here — to stop.
func TestRenameMuteDoesNotOutwaitItsNetwork(t *testing.T) {
	h := newTestHub(t)
	blob, _ := json.Marshal(FiltersData{Ignores: map[string][]string{}, Mutes: []string{"libera\n#quiet"}})
	if err := h.store.SetSetting(context.Background(), filtersKey, string(blob)); err != nil {
		t.Fatal(err)
	}
	mutes := func() string {
		v, _ := h.store.Setting(context.Background(), filtersKey)
		var d FiltersData
		if err := json.Unmarshal([]byte(v), &d); err != nil {
			t.Fatal(err)
		}
		return strings.Join(d.Mutes, ",")
	}

	// The lock is busy for a moment (another settings write): it is waited for.
	h.syncedSettingsMu.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.renameMute(context.Background(), "libera", "#quiet", "#hush")
	}()
	time.Sleep(30 * time.Millisecond)
	h.syncedSettingsMu.Unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("renameMute did not finish once the lock was free")
	}
	if got := mutes(); got != "libera\n#hush" {
		t.Fatalf("mutes = %q, want the mute carried to #hush", got)
	}

	// The lock is held by someone waiting for this network to stop.
	h.syncedSettingsMu.Lock()
	defer h.syncedSettingsMu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done = make(chan struct{})
	go func() {
		defer close(done)
		h.renameMute(ctx, "libera", "#hush", "#again")
	}()
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("renameMute still waiting after its network's context ended")
	}
}

// The same through the event loop, as an edit of the network meets it: the
// edit holds the settings lock and stops the network, which cancels the
// loop's context and waits for the loop to return. A RENAME being handled
// at that moment must not keep it from returning.
func TestNetworkStopsWhileARenameWaitsForTheSettingsLock(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{
		ch: make(chan irc.Event, 16), name: "libera", nick: "AlteredParadox",
		chans: map[string][]irc.Member{"#here": {{Nick: "AlteredParadox"}}},
	}
	bg := context.Background()
	if _, err := h.store.Append(bg, "libera", "#boaring", store.Message{
		Time: time.UnixMilli(1000), MsgID: "a", Sender: "bob", Command: "PRIVMSG", Raw: ":bob!u@h PRIVMSG #boaring :a",
	}); err != nil {
		t.Fatal(err)
	}
	blob, _ := json.Marshal(FiltersData{Ignores: map[string][]string{}, Mutes: []string{"libera\n#boaring"}})
	if err := h.store.SetSetting(bg, filtersKey, string(blob)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		h.Run(ctx, conn)
	}()
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	defer s.Close()

	h.syncedSettingsMu.Lock() // the edit, from here to the end of the test
	defer h.syncedSettingsMu.Unlock()
	conn.ch <- irc.Event{Network: "libera", Kind: irc.EventMessage, Time: time.Now(),
		Msg: ircv4.MustParseMessage(":op!u@h RENAME #boaring #boring :Typo fix")}
	// The buffer has moved once this arrives; the mute is what comes next.
	recv(t, s, "buffer_renamed")
	time.Sleep(30 * time.Millisecond)
	cancel() // StopNetwork
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the network's event loop did not stop while the settings lock was held")
	}
}
