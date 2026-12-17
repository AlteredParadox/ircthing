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

func numericsHarness(t *testing.T) (*fakeConn, *Session, func(lines ...string)) {
	t.Helper()
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event, 32), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	t.Cleanup(s.Close)
	feed := func(lines ...string) {
		for _, l := range lines {
			conn.ch <- irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(l), Time: time.Now()}
		}
	}
	return conn, s, feed
}

// Invite-exception and ban-exception list replies ("/mode #chan I", "e")
// are shown like the ban list, whatever trailing parameters they carry
// (346 gained optional <who> <set-ts> in Modern IRC, 2026-08).
func TestExceptionListNumericsAreShown(t *testing.T) {
	_, s, feed := numericsHarness(t)
	cases := []struct{ line, want string }{
		{":srv 346 AlteredParadox #go *!*@trusted op!u@h 1797500000", "#go *!*@trusted op!u@h 1797500000"},
		{":srv 347 AlteredParadox #go :End of channel invite list", "#go End of channel invite list"},
		{":srv 348 AlteredParadox #go *!*@exempt", "#go *!*@exempt"},
		{":srv 349 AlteredParadox #go :End of channel exception list", "#go End of channel exception list"},
	}
	for _, c := range cases {
		feed(c.line)
		if got := decode[ServerInfoData](t, recv(t, s, "server_info")).Text; got != c.want {
			t.Fatalf("%s: server_info = %q, want %q", c.line, got, c.want)
		}
	}
}
