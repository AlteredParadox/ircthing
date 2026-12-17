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
	"strings"
	"testing"
	"time"

	"ircthing/internal/irc"
	"ircthing/internal/store"

	ircv4 "gopkg.in/irc.v4"
)

func TestServicesTarget(t *testing.T) {
	for target, want := range map[string]bool{
		"NickServ": true, "nickserv": true, "ChanServ": true, "AuthServ": true, "BotServ": true,
		"NickServ@services.libera.chat": true, "Q@CServe.quakenet.org": true, "x@channels.undernet.org": true,
		"Q": false, "x": false, "alice": false, "#nickserv": false, "observ": false, "": false, "q@": false,
		"Observer": false, "Conserv": false, "preserv": false, "deserv@host": false, // ordinary nicks ending in "serv"
	} {
		if got := servicesTarget(target); got != want {
			t.Errorf("servicesTarget(%q) = %v, want %v", target, got, want)
		}
	}
}

// A password sent to services must not end up in scrollback or search,
// whichever way the line reaches storage: our own send on a server without
// echo-message, the server's echo of it, or a later history replay.
func TestServicesMessagesAreNotStored(t *testing.T) {
	const secret = "tr0ub4dor-secret"
	holds := func(t *testing.T, h *Hub, where string) {
		t.Helper()
		ctx := context.Background()
		for _, buffer := range []string{"NickServ", "Q@CServe.quakenet.org", "*"} {
			msgs, err := h.store.Latest(ctx, "libera", buffer, 50)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range msgs {
				if strings.Contains(m.Raw, secret) || strings.Contains(m.Text, secret) {
					t.Fatalf("%s: the secret is stored in %q: %+v", where, buffer, m)
				}
			}
		}
		if hits, err := h.store.Search(ctx, store.SearchOptions{Network: "libera", Query: secret}); err != nil || len(hits) != 0 {
			t.Fatalf("%s: search finds the secret: %v (err %v)", where, hits, err)
		}
	}
	stored := func(t *testing.T, h *Hub, buffer string) []store.Message {
		t.Helper()
		msgs, err := h.store.Latest(context.Background(), "libera", buffer, 50)
		if err != nil {
			t.Fatal(err)
		}
		return msgs
	}

	t.Run("own send, no echo", func(t *testing.T) {
		h := newTestHub(t)
		conn := &fakeConn{ch: make(chan irc.Event, 4), name: "libera", nick: "AlteredParadox"}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go h.Run(ctx, conn)
		waitForNetwork(t, h, "libera")
		s := h.NewSession()
		defer s.Close()
		s.Handle(ctx, request(t, "send", 1, SendData{Network: "libera", Target: "NickServ", Text: "IDENTIFY " + secret}))
		recv(t, s, "ok", "event", "buffers_changed")
		// The password went to the server as typed...
		if sent := conn.sentMsgs(); len(sent) != 1 || !strings.Contains(sent[0].String(), secret) {
			t.Fatalf("sent = %v, want the real command on the wire", sent)
		}
		// ...and a row records that something was said, not what.
		if msgs := stored(t, h, "NickServ"); len(msgs) != 1 || !strings.Contains(msgs[0].Raw, servicesPlaceholder) {
			t.Fatalf("stored = %+v, want one row with the placeholder", msgs)
		}
		holds(t, h, "own send")
	})

	t.Run("server echo and history replay", func(t *testing.T) {
		h := newTestHub(t)
		conn := &fakeConn{ch: make(chan irc.Event, 8), name: "libera", nick: "AlteredParadox", caps: map[string]bool{"echo-message": true}}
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
		feed("@msgid=e1 :AlteredParadox!u@h PRIVMSG NickServ :IDENTIFY " + secret)
		ev := decode[EventData](t, recv(t, s, "event", "buffers_changed"))
		if strings.Contains(ev.Raw, secret) || !strings.Contains(ev.Raw, servicesPlaceholder) {
			t.Fatalf("echo pushed to clients as %q", ev.Raw)
		}
		feed(
			":srv BATCH +h1 chathistory Q@CServe.quakenet.org",
			"@batch=h1;msgid=r1;time=2026-07-15T00:00:01.000Z :AlteredParadox!u@h PRIVMSG Q@CServe.quakenet.org :AUTH me "+secret,
			":srv BATCH -h1",
		)
		recv(t, s, "history_changed", "buffers_changed", "event")
		holds(t, h, "echo and replay")
		// What services answer is kept as it is.
		feed(":NickServ!s@services NOTICE AlteredParadox :You are now identified for AlteredParadox")
		recv(t, s, "event", "buffers_changed", "history_changed")
		kept := false
		for _, buffer := range []string{"*", "NickServ"} {
			for _, m := range stored(t, h, buffer) {
				kept = kept || strings.Contains(m.Raw, "You are now identified")
			}
		}
		if !kept {
			t.Fatal("the services reply was not stored")
		}
	})

	// Ordinary conversation is untouched — also with someone whose nick
	// merely ends in "serv".
	for _, line := range []string{
		":a!u@h PRIVMSG bob :my password is not " + secret,
		":a!u@h PRIVMSG Conserv :see you at the " + secret,
	} {
		if m := ircv4.MustParseMessage(line); scrubServices(m) != m {
			t.Fatalf("an ordinary private message was scrubbed: %q", line)
		}
	}

	// No echo-message, but chathistory: the row our own send stored and the
	// replay of that line later must be recognised as one message — both
	// carry the placeholder — or every reconnect would add a second copy.
	t.Run("own send, then its history replay", func(t *testing.T) {
		h := newTestHub(t)
		conn := &fakeConn{ch: make(chan irc.Event, 8), name: "libera", nick: "AlteredParadox"}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go h.Run(ctx, conn)
		waitForNetwork(t, h, "libera")
		s := h.NewSession()
		defer s.Close()
		s.Handle(ctx, request(t, "send", 1, SendData{Network: "libera", Target: "NickServ", Text: "IDENTIFY " + secret}))
		recv(t, s, "ok", "event", "buffers_changed")
		for _, line := range []string{
			":srv BATCH +h1 chathistory NickServ",
			"@batch=h1;msgid=r1;time=" + time.Now().UTC().Format("2006-01-02T15:04:05.000Z") + " :AlteredParadox!u@h PRIVMSG NickServ :IDENTIFY " + secret,
			":srv BATCH -h1",
		} {
			conn.ch <- irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
		}
		recv(t, s, "history_changed", "buffers_changed", "event")
		msgs := stored(t, h, "NickServ")
		if len(msgs) != 1 || msgs[0].MsgID != "r1" {
			t.Fatalf("after the replay: %+v, want the one row, now carrying the server's msgid", msgs)
		}
		holds(t, h, "send then replay")
	})
}
