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

	"ircthing/internal/irc"
)

// "TOPIC <channel> :" clears a topic (Modern IRC: "If <topic> is an empty
// string, the topic for the channel will be cleared"). It is the one
// command where an empty parameter is meaningful; everywhere else — and in
// any other position — an empty parameter is still refused.
func TestCommandTopicClear(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	defer s.Close()

	s.Handle(ctx, request(t, "command", 1, CommandData{Network: "libera", Command: "TOPIC", Params: []string{"#go", ""}}))
	recv(t, s, "ok")
	sent := conn.sentMsgs()
	if len(sent) != 1 || sent[0].String() != "TOPIC #go :" {
		t.Fatalf("sent = %v, want TOPIC #go :", sent)
	}

	refused := []CommandData{
		{Network: "libera", Command: "TOPIC", Params: []string{"", ""}},          // empty channel
		{Network: "libera", Command: "TOPIC", Params: []string{""}},              // empty channel, no topic
		{Network: "libera", Command: "TOPIC", Params: []string{"#a b", ""}},      // space in the channel
		{Network: "libera", Command: "KICK", Params: []string{"#go", "bob", ""}}, // empty elsewhere
		{Network: "libera", Command: "NOTICE", Params: []string{"bob", ""}},
	}
	for i, d := range refused {
		s.Handle(ctx, request(t, "command", int64(10+i), d))
		if got := decode[ErrorData](t, recv(t, s, "error")); got.Code != "bad_request" {
			t.Fatalf("%+v: error code = %q, want bad_request", d, got.Code)
		}
	}
	if n := len(conn.sentMsgs()); n != 1 {
		t.Fatalf("a refused command reached the wire: %v", conn.sentMsgs())
	}
}
