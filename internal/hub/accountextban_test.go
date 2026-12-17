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

// The buffer list tells the browser which ban mask matches an account on
// each network (ISUPPORT ACCOUNTEXTBAN + EXTBAN), so it can offer "ban
// account"; nothing is sent when the server advertises none.
func TestBuffersCarryAccountExtban(t *testing.T) {
	for _, want := range []string{"$R:", ""} {
		h := newTestHub(t)
		conn := &fakeConn{ch: make(chan irc.Event), name: "libera", nick: "AlteredParadox", extban: want}
		ctx, cancel := context.WithCancel(context.Background())
		go h.Run(ctx, conn)
		waitForNetwork(t, h, "libera")
		s := h.NewSession()
		s.Handle(ctx, request(t, "get_buffers", 1, nil))
		data := decode[BuffersData](t, recv(t, s, "buffers"))
		if len(data.Networks) != 1 || data.Networks[0].AccountExtban != want {
			t.Fatalf("networks = %+v, want account_extban %q", data.Networks, want)
		}
		s.Close()
		cancel()
	}
}
