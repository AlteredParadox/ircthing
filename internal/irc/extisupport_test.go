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
	"time"
)

// draft/extended-isupport: with the capability enabled we ask for the
// ISUPPORT list before registration completes, apply the 005 lines that
// come back (in a draft/isupport batch, addressed to "*") as they arrive,
// and so know the server's parameters at 001 even though the server — as
// the spec allows — sends no 005 afterwards.
func TestManagerExtendedISupport(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))
	s := accept(t, conns)

	s.readCmd("USER")
	s.send("CAP * LS :batch draft/extended-isupport multi-prefix")
	req := s.readCmd("CAP")
	if req.Param(0) != "REQ" {
		t.Fatalf("after LS: %q, want CAP REQ", req.String())
	}
	s.send("CAP * ACK :" + req.Trailing())
	// ISUPPORT is requested before CAP END.
	if next := s.read(); next.Command != "ISUPPORT" {
		t.Fatalf("after ACK: %q, want ISUPPORT first", next.String())
	}
	if end := s.read(); end.Command != "CAP" || end.Param(0) != "END" {
		t.Fatalf("then: %q, want CAP END", end.String())
	}
	s.send(":irc.test BATCH +is1 draft/isupport")
	s.send("@batch=is1 :irc.test 005 * CHANTYPES=#! NICKLEN=9 CASEMAPPING=ascii :are supported by this server")
	s.send(":irc.test BATCH -is1")
	s.send(":irc.test 001 AlteredParadox :Welcome")
	waitState(t, m, StateRegistered)

	if got := m.ChanTypes(); got != "#!" {
		t.Fatalf("CHANTYPES at registration = %q, want #! from the pre-registration 005", got)
	}
	if !m.IsChannel("!ops") || m.IsChannel("&local") {
		t.Fatal("channel detection does not follow the pre-registration CHANTYPES")
	}
	if v, ok := m.isup.Raw("NICKLEN"); !ok || v != "9" {
		t.Fatalf("NICKLEN = %q, %v", v, ok)
	}

	// A later update in another draft/isupport batch still applies.
	s.send(":irc.test BATCH +is2 draft/isupport")
	s.send("@batch=is2 :irc.test 005 AlteredParadox NICKLEN=30 :are supported by this server")
	s.send(":irc.test BATCH -is2")
	deadline := time.Now().Add(5 * time.Second)
	for {
		if v, _ := m.isup.Raw("NICKLEN"); v == "30" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("post-registration ISUPPORT update never applied")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// Without the capability nothing changes: no ISUPPORT command is sent.
func TestManagerNoISupportCommandWithoutCap(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))
	s := accept(t, conns)
	s.readCmd("USER")
	s.send("CAP * LS :batch multi-prefix")
	req := s.readCmd("CAP")
	s.send("CAP * ACK :" + req.Trailing())
	if end := s.read(); end.Command != "CAP" || end.Param(0) != "END" {
		t.Fatalf("after ACK: %q, want CAP END with no ISUPPORT before it", end.String())
	}
	s.send(":irc.test 001 AlteredParadox :Welcome")
	waitState(t, m, StateRegistered)
}
