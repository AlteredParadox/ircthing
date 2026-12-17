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

// The member list is "known" only once a NAMES reply has completed. Before
// that it holds whoever joined since we did — under no-implicit-names that
// is all it ever holds until the channel is looked at — and absence from it
// proves nothing.
func TestRosterInChannelKnowsWhenNamesIsComplete(t *testing.T) {
	r := testRoster()
	if _, _, joined := r.inChannel("#go", "bob"); joined {
		t.Fatal("joined a channel we are not in")
	}
	feed(t, r, joinGo, ":carol!c@h JOIN #go")
	if member, known, joined := r.inChannel("#GO", "Carol"); !member || known || !joined {
		t.Fatalf("after live JOINs only: member=%v known=%v joined=%v, want member, list not known", member, known, joined)
	}
	if member, known, _ := r.inChannel("#go", "bot"); member || known {
		t.Fatalf("a nick not seen yet: member=%v known=%v, want neither — the list is partial", member, known)
	}
	feed(t, r,
		":srv 353 AlteredParadox = #go :@bot carol AlteredParadox",
		":srv 366 AlteredParadox #go :end",
	)
	if member, known, _ := r.inChannel("#go", "bot"); !member || !known {
		t.Fatalf("after NAMES: member=%v known=%v, want both", member, known)
	}
	if member, known, _ := r.inChannel("#go", "mallory"); member || !known {
		t.Fatalf("an outsider after NAMES: member=%v known=%v, want a known absence", member, known)
	}
}
