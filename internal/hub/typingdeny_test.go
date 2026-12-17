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

// A server that blocks the +typing client tag (ISUPPORT CLIENTTAGDENY)
// would drop our typing TAGMSGs silently, so they are not sent at all.
func TestTypingNotSentWhenServerDeniesTheTag(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{
		ch: make(chan irc.Event), name: "libera", nick: "AlteredParadox",
		caps:     map[string]bool{"message-tags": true},
		denyTags: map[string]bool{"typing": true},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	defer s.Close()

	// Seq set, so the handler acks once it is done — a fence for "nothing
	// was sent" without sleeping.
	s.Handle(ctx, request(t, "typing", 1, TypingData{Network: "libera", Buffer: "#go", State: "active"}))
	recv(t, s, "ok")
	if sent := conn.sentMsgs(); len(sent) != 0 {
		t.Fatalf("typing sent despite CLIENTTAGDENY: %v", sent)
	}
}
