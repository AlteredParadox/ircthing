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

// account-extban: ACCOUNTEXTBAN names the extended ban type that matches an
// account, EXTBAN gives the prefix extended bans start with (which may be
// empty). The first two cases are the spec's examples.
func TestISupportAccountExtban(t *testing.T) {
	cases := []struct{ name, tokens, want string }{
		{"short name", "EXTBAN=$,ARar ACCOUNTEXTBAN=R", "$R:"},
		{"long names: first is used", "EXTBAN=~,a ACCOUNTEXTBAN=a,account", "~a:"},
		{"no prefix character", "EXTBAN=,ABCxyz ACCOUNTEXTBAN=account", "account:"},
		{"not advertised", "EXTBAN=$,ARar", ""},
		{"ACCOUNTEXTBAN without EXTBAN", "ACCOUNTEXTBAN=R", ""},
		{"empty ACCOUNTEXTBAN", "EXTBAN=$,ARar ACCOUNTEXTBAN=", ""},
		{"multi-character prefix is not a prefix", "EXTBAN=$$,ARar ACCOUNTEXTBAN=R", ""},
		{"name that would break the mask", "EXTBAN=$,ARar ACCOUNTEXTBAN=a:b", ""},
		{"withdrawn", "EXTBAN=$,ARar ACCOUNTEXTBAN=R -ACCOUNTEXTBAN", ""},
	}
	for _, c := range cases {
		s := newISupport()
		feed005(s, c.tokens)
		if got := s.AccountExtban(); got != c.want {
			t.Errorf("%s: AccountExtban = %q, want %q", c.name, got, c.want)
		}
	}
}
