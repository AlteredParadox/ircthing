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

// Account-state numerics reach the server buffer, so a mid-session SASL
// re-authentication — or its failure — is visible. 900/901 show only their
// human sentence, not the hostmask and account parameters before it.
func TestAccountNumericsAreShown(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event, 8), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	defer s.Close()

	cases := []struct{ line, want string }{
		{":srv 900 AlteredParadox AlteredParadox!u@h acct :You are now logged in as acct", "You are now logged in as acct"},
		{":srv 901 AlteredParadox AlteredParadox!u@h :You are now logged out", "You are now logged out"},
		{":srv 904 AlteredParadox :SASL authentication failed", "SASL authentication failed"},
	}
	for _, c := range cases {
		conn.ch <- irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(c.line), Time: time.Now()}
		if got := decode[ServerInfoData](t, recv(t, s, "server_info")); got.Text != c.want {
			t.Fatalf("%s: server_info = %q, want %q", c.line, got.Text, c.want)
		}
	}
	// 903 only repeats 900.
	conn.ch <- irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(":srv 903 AlteredParadox :SASL authentication successful"), Time: time.Now()}
	expectSilence(t, s)
}
