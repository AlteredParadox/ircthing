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

	ircv4 "gopkg.in/irc.v4"
)

// A live NICK that renames US must reach the browser even when we share no
// channel (the QUIT/NICK fan-out has no buffer to land in then): the "state"
// push carries the new nick and a server_info line confirms it in the server
// buffer. Someone else's NICK, and a replayed one, announce nothing.
func TestOwnNickChangeIsAnnounced(t *testing.T) {
	h := newTestHub(t)
	// The manager applies the rename before the hub sees the event, so the
	// connection already reports the new nick.
	conn := &fakeConn{ch: make(chan irc.Event, 8), name: "libera", nick: "NewNick"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	defer s.Close()

	ev := func(line string, affected ...string) irc.Event {
		return irc.Event{
			Network: "libera", Kind: irc.EventMessage,
			Msg: ircv4.MustParseMessage(line), Affected: affected, Time: time.Now(),
		}
	}

	// No shared channel: nothing but the announcement tells the client.
	// The new name is matched under the network casemapping.
	conn.ch <- ev(":AlteredParadox!u@h NICK newnick")
	st := decode[StateData](t, recv(t, s, "state", "members_changed"))
	if st.Network != "libera" || st.Nick != "NewNick" {
		t.Fatalf("state push = %+v, want nick NewNick on libera", st)
	}
	info := decode[ServerInfoData](t, recv(t, s, "server_info", "members_changed"))
	if info.Network != "libera" || info.Text != "You are now known as NewNick" {
		t.Fatalf("server_info push = %+v", info)
	}

	// Someone else's rename is only the per-channel scrollback line.
	conn.ch <- ev(":bob!u@h NICK bobby", "#go")
	if got := decode[EventData](t, recv(t, s, "event", "members_changed")); got.Command != "NICK" || got.Buffer != "#go" {
		t.Fatalf("NICK push = %+v", got)
	}
	expectSilence(t, s)

	// A replayed NICK to our current name (history from before a later
	// rename back) is scrollback, not a live rename.
	conn.ch <- ev(":srv BATCH +r1 chathistory #go")
	conn.ch <- ev("@batch=r1;msgid=n1;time=2026-07-16T00:00:01.000Z :Old!u@h NICK NewNick")
	conn.ch <- ev(":srv BATCH -r1")
	recv(t, s, "history_changed", "event", "members_changed")
	expectSilence(t, s)
}

// A live MODE on our own nick has no buffer to persist into; it is shown as
// a server-buffer line instead of vanishing. Channel modes and other users'
// modes are not announced this way.
func TestOwnUserModeIsAnnounced(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event, 8), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	defer s.Close()

	ev := func(line string) irc.Event {
		return irc.Event{
			Network: "libera", Kind: irc.EventMessage,
			Msg: ircv4.MustParseMessage(line), Time: time.Now(),
		}
	}

	conn.ch <- ev(":AlteredParadox!u@h MODE alteredparadox :+i")
	info := decode[ServerInfoData](t, recv(t, s, "server_info", "members_changed"))
	if info.Network != "libera" || info.Text != "User mode AlteredParadox +i" {
		t.Fatalf("server_info push = %+v", info)
	}

	// The reply to "/mode <ournick>" is forwarded too.
	conn.ch <- ev(":srv 221 AlteredParadox +Zi")
	if info := decode[ServerInfoData](t, recv(t, s, "server_info")); info.Text != "+Zi" {
		t.Fatalf("221 push = %+v", info)
	}

	// A channel MODE stays a channel scrollback event, with no extra line.
	conn.ch <- ev(":op!u@h MODE #go +m")
	if got := decode[EventData](t, recv(t, s, "event", "members_changed")); got.Command != "MODE" || got.Buffer != "#go" {
		t.Fatalf("channel MODE push = %+v", got)
	}
	expectSilence(t, s)
}
