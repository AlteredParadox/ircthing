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

// The draft/ICON ISUPPORT value is server-controlled: only a plain absolute
// http(s) URL is passed on, with the {size} template filled in. The two
// accepted shapes are the spec's examples.
func TestNetworkIconValidation(t *testing.T) {
	cases := []struct{ raw, want string }{
		{"https://example.org/icon.svg", "https://example.org/icon.svg"},
		{"https://example.net/icon.png?size={size}", "https://example.net/icon.png?size=32"},
		{"http://example.org/icon.png", "http://example.org/icon.png"},
		{"", ""},
		{"javascript:alert(1)", ""},
		{"data:image/png;base64,AAAA", ""},
		{"file:///etc/passwd", ""},
		{"//example.org/icon.png", ""},
		{"/icon.png", ""},
		{"https://user:pw@example.org/icon.png", ""},
		{"https:///icon.png", ""},
		{"not a url", ""},
	}
	for _, c := range cases {
		if got := networkIcon(c.raw); got != c.want {
			t.Errorf("networkIcon(%q) = %q, want %q", c.raw, got, c.want)
		}
	}
}

func TestBuffersCarryNetworkIcon(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{
		ch: make(chan irc.Event), name: "libera", nick: "AlteredParadox",
		isupport: map[string]string{"draft/ICON": "https://example.net/icon.png?size={size}"},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	defer s.Close()
	s.Handle(ctx, request(t, "get_buffers", 1, nil))
	data := decode[BuffersData](t, recv(t, s, "buffers"))
	if len(data.Networks) != 1 || data.Networks[0].Icon != "https://example.net/icon.png?size=32" {
		t.Fatalf("networks = %+v", data.Networks)
	}
}
