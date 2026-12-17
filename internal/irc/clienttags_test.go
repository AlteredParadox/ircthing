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

// CLIENTTAGDENY (message-tags): a comma-separated list of blocked
// client-only tags, "*" for all of them, "-tag" to exempt one from a
// catch-all; "an empty or missing CLIENTTAGDENY … indicates that all
// client-only tags are allowed". The four value shapes are the spec's own
// examples.
func TestISupportClientTagDeny(t *testing.T) {
	cases := []struct {
		name   string
		tokens string // "" = token absent
		typing bool
		foo    bool
	}{
		{"absent", "", true, true},
		{"empty", "CLIENTTAGDENY=", true, true},
		{"all blocked", "CLIENTTAGDENY=*", false, false},
		{"all but exemptions", "CLIENTTAGDENY=*,-foo,-example/bar", false, true},
		{"only listed", "CLIENTTAGDENY=foo,example/bar", true, false},
		{"typing listed", "CLIENTTAGDENY=typing", false, true},
		{"typing exempt", "CLIENTTAGDENY=*,-typing", true, false},
		{"withdrawn", "CLIENTTAGDENY=* -CLIENTTAGDENY", true, true},
	}
	for _, c := range cases {
		s := newISupport()
		if c.tokens != "" {
			feed005(s, c.tokens)
		}
		if got := s.ClientTagAllowed("typing"); got != c.typing {
			t.Errorf("%s: typing allowed = %v, want %v", c.name, got, c.typing)
		}
		if got := s.ClientTagAllowed("foo"); got != c.foo {
			t.Errorf("%s: foo allowed = %v, want %v", c.name, got, c.foo)
		}
	}
}
