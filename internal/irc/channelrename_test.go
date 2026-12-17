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

// A RENAME (draft/channel-rename) "preserves all channel state, such as
// membership, mode and topic": the roster answers under the new name, and
// a reconnect rejoins the channel under the name it has now.
func TestManagerChannelRename(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	m := startManager(t, testCfg(ln.Addr().String()))
	s := accept(t, conns)
	s.registerCaps("AlteredParadox", "draft/channel-rename")
	waitState(t, m, StateRegistered)
	if !m.CapEnabled("draft/channel-rename") {
		t.Fatal("draft/channel-rename was offered but not negotiated")
	}

	s.send(":AlteredParadox!u@h JOIN #boaring")
	s.send(":srv 332 AlteredParadox #boaring :the topic")
	s.send(":srv 353 AlteredParadox = #boaring :@op alice AlteredParadox")
	s.send(":srv 366 AlteredParadox #boaring :End of /NAMES list")
	s.send(":op!u@h RENAME #boaring #boring :Typo fix")

	deadline := time.Now().Add(5 * time.Second)
	for {
		topic, members, ok := m.Channel("#boring")
		if ok && topic == "the topic" && len(members) == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("#boring after RENAME: topic=%q members=%v ok=%v", topic, members, ok)
		}
		time.Sleep(2 * time.Millisecond)
	}
	if _, _, ok := m.Channel("#boaring"); ok {
		t.Fatal("the old name still has roster state")
	}

	// A rename of a channel we are not in, or to a non-channel, changes nothing.
	s.send(":op!u@h RENAME #elsewhere #other :x")
	s.send(":op!u@h RENAME #boring notachannel :x")

	// Reconnect: the rejoin uses the new name.
	s.c.Close()
	waitState(t, m, StateDisconnected)
	s2 := accept(t, conns)
	s2.registerCaps("AlteredParadox", "draft/channel-rename")
	if join := s2.readCmd("JOIN"); join.Param(0) != "#boring" {
		t.Fatalf("rejoin = %q, want JOIN #boring", join.String())
	}
}
