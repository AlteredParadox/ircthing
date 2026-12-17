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
	"testing"
	"time"

	"ircthing/internal/irc"

	ircv4 "gopkg.in/irc.v4"
)

// The server-time spec's own example is a leap second,
// "@time=2012-06-30T23:59:60.419Z". Go rejects second 60, which used to
// make the message fall back to its receipt time; it is now pinned to the
// last millisecond of :59 (see parseServerTime for why not forward).
func TestServerTimeLeapSecond(t *testing.T) {
	at := func(tag string) (time.Time, bool) {
		return serverTime(irc.Event{
			Network: "n", Kind: irc.EventMessage, Time: time.Now(),
			Msg: ircv4.MustParseMessage("@time=" + tag + " :a!u@h PRIVMSG #c :hi"),
		})
	}
	leap, ok := at("2012-06-30T23:59:60.419Z")
	want := time.Date(2012, 6, 30, 23, 59, 59, 999e6, time.UTC)
	if !ok || !leap.Equal(want) {
		t.Fatalf("leap second = %v (ok %v), want %v", leap, ok, want)
	}
	// It must sort — and, as an exclusive AFTER cursor, resume — before the
	// first real message of the next day, and not before the second it
	// follows.
	if next, ok := at("2012-07-01T00:00:00.100Z"); !ok || !next.After(leap) {
		t.Fatalf("first post-leap message %v does not sort after the leap second %v", next, leap)
	}
	if before, ok := at("2012-06-30T23:59:59.419Z"); !ok || before.After(leap) {
		t.Fatalf("a message from 23:59:59 (%v) sorts after the leap second %v", before, leap)
	}
	// Ordinary stamps are untouched; other out-of-range fields stay invalid.
	if got, ok := at("2012-06-30T23:59:59.419Z"); !ok || !got.Equal(time.Date(2012, 6, 30, 23, 59, 59, 419e6, time.UTC)) {
		t.Fatalf("ordinary stamp = %v (ok %v)", got, ok)
	}
	for _, bad := range []string{"2012-06-30T23:59:61.000Z", "2012-06-30T23:60:60.000Z", "2012-06-30T23:59:60", "garbage:60"} {
		if got, ok := at(bad); ok {
			t.Fatalf("%q accepted as %v", bad, got)
		}
	}
}
