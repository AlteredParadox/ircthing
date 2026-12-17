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

package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// MessageByMsgID finds which buffer of a network holds a msgid, without
// being told the buffer; other networks and unknown ids find nothing.
func TestMessageByMsgID(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "m.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	add := func(network, buffer, msgid string) {
		t.Helper()
		if _, err := s.Append(ctx, network, buffer, Message{
			Time: time.UnixMilli(1000), MsgID: msgid, Sender: "bob", Command: "PRIVMSG", Raw: ":bob!u@h PRIVMSG " + buffer + " :" + msgid,
		}); err != nil {
			t.Fatal(err)
		}
	}
	add("libera", "#go", "a")
	add("libera", "alice", "b")
	add("oftc", "#go", "c")

	m, ok, err := s.MessageByMsgID(ctx, "libera", "b")
	if err != nil || !ok || m.Target != "alice" || m.MsgID != "b" || m.Sender != "bob" || m.Network != "libera" {
		t.Fatalf("lookup of b = %+v, %v, %v", m, ok, err)
	}
	if m, ok, _ := s.MessageByMsgID(ctx, "libera", "a"); !ok || m.Target != "#go" {
		t.Fatalf("lookup of a = %+v, %v", m, ok)
	}
	for _, miss := range [][2]string{{"libera", "c"}, {"libera", "nope"}, {"libera", ""}, {"ghost", "a"}} {
		if m, ok, err := s.MessageByMsgID(ctx, miss[0], miss[1]); err != nil || ok {
			t.Fatalf("lookup of %q on %q = %+v, %v, %v; want not found", miss[1], miss[0], m, ok, err)
		}
	}
}
