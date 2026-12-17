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
	"net"
	"testing"
)

// After a part (or kick) and rejoin on the same connection the roster was
// rebuilt from NAMES alone, so members who were already there had no
// account or away state until the next reconnect: the WHOX was "done" for
// the connection. A fresh self-JOIN must re-arm it; a mere NAMES refresh
// must still not repeat it.
func TestManagerWHOXAgainAfterRejoin(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))
	s := accept(t, conns)
	s.register("AlteredParadox")
	waitState(t, m, StateRegistered)
	s.send(":srv 005 AlteredParadox WHOX :are supported by this server")

	join := func() {
		s.send(":AlteredParadox!u@h JOIN #go")
		s.send(":srv 353 AlteredParadox = #go :alice AlteredParadox")
		s.send(":srv 366 AlteredParadox #go :End of /NAMES list")
	}
	join()
	if who := s.readCmd("WHO"); who.Param(0) != "#go" {
		t.Fatalf("first WHO = %q", who.String())
	}

	// Leaving and coming back queries again. (That a NAMES refresh WITHOUT
	// a new JOIN does not is covered by TestManagerWHOXOnJoin.)
	s.send(":AlteredParadox!u@h PART #go")
	join()
	if who := s.readCmd("WHO"); who.Param(0) != "#go" || who.Param(1) != "%tnfa,"+whoxToken {
		t.Fatalf("WHO after rejoin = %q", who.String())
	}

	// Same after being kicked.
	s.send(":op!u@h KICK #go AlteredParadox :bye")
	join()
	if who := s.readCmd("WHO"); who.Param(0) != "#go" {
		t.Fatalf("WHO after kick+rejoin = %q", who.String())
	}
}
