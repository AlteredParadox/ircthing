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
	"strings"
	"testing"
	"time"

	ircv4 "gopkg.in/irc.v4"
)

// CTCP TIME answers in UTC: "New implementations SHOULD default to UTC time
// for privacy reasons" (Modern IRC) — the host's zone says where it sits.
func TestCTCPTimeIsUTC(t *testing.T) {
	saved := time.Local
	time.Local = time.FixedZone("TEST", 5*3600)
	defer func() { time.Local = saved }()

	reply := ctcpReply(ircv4.MustParseMessage(":pal!u@h PRIVMSG AlteredParadox :\x01TIME\x01"))
	if reply == nil {
		t.Fatal("no reply to CTCP TIME")
	}
	text := strings.Trim(reply.Trailing(), "\x01")
	if !strings.HasPrefix(text, "TIME ") || !strings.HasSuffix(text, " UTC") {
		t.Fatalf("reply = %q, want a UTC time", text)
	}
	if strings.Contains(text, "TEST") {
		t.Fatalf("reply = %q leaks the local zone", text)
	}
}
