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

	ircv4 "gopkg.in/irc.v4"
)

// "The NEW subcommand can also update the value of an existing capability"
// (capability-negotiation, clarified 2026-03-13). The cap is already
// enabled, so there is no REQ/ACK round trip to publish the value on: it
// must be replaced by the NEW itself.
func TestCapNotifyNEWUpdatesEnabledCapValue(t *testing.T) {
	m, err := NewManager(Config{Addr: "irc.test:6667", Nick: "AlteredParadox", AllowPlaintext: true})
	if err != nil {
		t.Fatal(err)
	}
	parse := ircv4.MustParseMessage

	// First announcement: REQ, and the value is published on the ACK.
	out := m.handleCapNotify(parse(":srv CAP AlteredParadox NEW :draft/multiline=max-bytes=4096,max-lines=24"))
	if len(out) != 1 || out[0].Param(1) != "draft/multiline" {
		t.Fatalf("first NEW: out = %v, want one CAP REQ :draft/multiline", out)
	}
	m.handleCapNotify(parse(":srv CAP AlteredParadox ACK :draft/multiline"))
	if got := m.CapValue("draft/multiline"); got != "max-bytes=4096,max-lines=24" {
		t.Fatalf("value after ACK = %q", got)
	}

	// A NEW for the enabled cap replaces the value and requests nothing.
	out = m.handleCapNotify(parse(":srv CAP AlteredParadox NEW :draft/multiline=max-bytes=8192,max-lines=50 unknown-cap=x"))
	if len(out) != 0 {
		t.Fatalf("update NEW sent %v, want nothing (cap already enabled)", out)
	}
	if got := m.CapValue("draft/multiline"); got != "max-bytes=8192,max-lines=50" {
		t.Fatalf("value after update NEW = %q", got)
	}
	if !m.CapEnabled("draft/multiline") {
		t.Fatal("update NEW disabled the capability")
	}
	if lim := parseMultilineLimits(m.CapValue("draft/multiline")); lim.maxBytes != 8192 || lim.maxLines != 50 {
		t.Fatalf("multiline limits = %+v, want 8192/50", lim)
	}

	// A NEW without a value clears it: that is what the server now advertises.
	m.handleCapNotify(parse(":srv CAP AlteredParadox NEW :draft/multiline"))
	if got := m.CapValue("draft/multiline"); got != "" {
		t.Fatalf("value after valueless NEW = %q, want empty", got)
	}

	// An unwanted cap's value is never stored, enabled or not.
	if got := m.CapValue("unknown-cap"); got != "" {
		t.Fatalf("unwanted cap value stored: %q", got)
	}
}

// Servers that predate the 2026-03 ratification still advertise the cap as
// draft/no-implicit-names; it must enable the lazy NAMES path just the same.
func TestManagerEnsureNamesUnderDraftCapName(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))

	s := accept(t, conns)
	s.registerCaps("AlteredParadox", "draft/no-implicit-names")
	waitState(t, m, StateRegistered)

	if !m.CapEnabled("draft/no-implicit-names") {
		t.Fatal("draft/no-implicit-names was offered but not negotiated")
	}
	m.EnsureNames("#go")
	if got := s.readCmd("NAMES").Param(0); got != "#go" {
		t.Fatalf("NAMES target = %q", got)
	}
}
