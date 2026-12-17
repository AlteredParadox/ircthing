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

import "testing"

// ISupport hands the hub the raw value of a token it only passes along —
// the network icon — and "" for one the server does not advertise.
func TestManagerISupportAccessor(t *testing.T) {
	m, err := NewManager(Config{Addr: "irc.test:6667", Nick: "AlteredParadox", AllowPlaintext: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := m.ISupport("draft/ICON"); got != "" {
		t.Fatalf("before any 005: %q, want empty", got)
	}
	feed005(m.isup, "NETWORK=Example draft/ICON=https://example.net/icon.png?size={size}")
	if got := m.ISupport("draft/ICON"); got != "https://example.net/icon.png?size={size}" {
		t.Fatalf("draft/ICON = %q", got)
	}
	if got := m.ISupport("NETWORK"); got != "Example" {
		t.Fatalf("NETWORK = %q", got)
	}
	feed005(m.isup, "-draft/ICON")
	if got := m.ISupport("draft/ICON"); got != "" {
		t.Fatalf("after withdrawal: %q, want empty", got)
	}
}
