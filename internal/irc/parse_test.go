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
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	ircv4 "gopkg.in/irc.v4"
)

// A line that does not parse is an error, whatever is wrong with it.
func TestParseLineMalformed(t *testing.T) {
	for _, tc := range []struct {
		line string
		want error
	}{
		{"", ircv4.ErrZeroLengthMessage},
		{"\r\n", ircv4.ErrZeroLengthMessage},
		{"@a", ircv4.ErrMissingDataAfterTags},
		{"@a ", ircv4.ErrMissingDataAfterTags},
		{"@a \r\n", ircv4.ErrMissingDataAfterTags},
		{"@ \r\n", ircv4.ErrMissingDataAfterTags},
		{"@time=2026-01-01T00:00:00.000Z \n", ircv4.ErrMissingDataAfterTags},
		{"@a  ", ircv4.ErrMissingCommand},
		{"@a :", ircv4.ErrMissingDataAfterPrefix},
		{"@a :nick ", ircv4.ErrMissingCommand},
		{":nick", ircv4.ErrMissingDataAfterPrefix},
		{":nick ", ircv4.ErrMissingCommand},
		{" ", ircv4.ErrMissingCommand},
	} {
		msg, err := ParseLine(tc.line)
		if !errors.Is(err, tc.want) || msg != nil {
			t.Errorf("ParseLine(%q) = %v, %v; want the error %v", tc.line, msg, err, tc.want)
		}
	}
}

func TestParseLineWellFormed(t *testing.T) {
	msg, err := ParseLine("@msgid=1;+reply=0 :nick!u@h PRIVMSG #chan :hello there\r\n")
	if err != nil {
		t.Fatal(err)
	}
	if msg.Command != "PRIVMSG" || msg.Prefix.Name != "nick" || msg.Tags["msgid"] != "1" ||
		len(msg.Params) != 2 || msg.Params[1] != "hello there" {
		t.Errorf("parsed as %+v", msg)
	}
	// Tags, then a command with no prefix.
	if msg, err = ParseLine("@a PING"); err != nil || msg.Command != "PING" {
		t.Errorf("@a PING: %v, %v", msg, err)
	}
}

// The reader skips empty lines and fails on a malformed one; the lines
// around it are unaffected.
func TestLineReader(t *testing.T) {
	r := newLineReader(strings.NewReader("PING :a\r\n\r\n\n@tag \r\nPING :b\r\n"))
	var seen []string
	r.debug = func(line string) { seen = append(seen, line) }
	if msg, err := r.ReadMessage(); err != nil || msg.Param(0) != "a" {
		t.Fatalf("first line: %v, %v", msg, err)
	}
	if msg, err := r.ReadMessage(); !errors.Is(err, ircv4.ErrMissingDataAfterTags) || msg != nil {
		t.Fatalf("malformed line: %v, %v", msg, err)
	}
	if msg, err := r.ReadMessage(); err != nil || msg.Param(0) != "b" {
		t.Fatalf("line after it: %v, %v", msg, err)
	}
	if _, err := r.ReadMessage(); err == nil {
		t.Fatal("no error at the end of input")
	}
	if len(seen) != 5 {
		t.Errorf("debug saw %d lines, want all 5: %q", len(seen), seen)
	}
}

func TestLineWithin(t *testing.T) {
	const limit = 1000
	tags := func(n int) ircv4.Tags { return ircv4.Tags{"k": strings.Repeat("v", n)} }
	prefix := &ircv4.Prefix{Name: "nick", User: "u", Host: "h"}
	for _, tc := range []struct {
		name     string
		msg      *ircv4.Message
		wantTags bool
		wantText string // "" = do not check
	}{
		{"short", &ircv4.Message{Tags: tags(10), Prefix: prefix, Command: "PRIVMSG", Params: []string{"#c", "hi there"}}, true, "hi there"},
		{"long text", &ircv4.Message{Tags: tags(10), Prefix: prefix, Command: "PRIVMSG", Params: []string{"#c", strings.Repeat("word ", 400)}}, true, ""},
		// The tags and the rest fit, the text does not: it goes entirely.
		{"tags to the limit", &ircv4.Message{Tags: tags(limit - 30), Prefix: prefix, Command: "PRIVMSG", Params: []string{"#c", "hello"}}, true, ""},
		// The tags part alone is limit-1 bytes.
		{"tags alone fill it", &ircv4.Message{Tags: tags(limit - 5), Prefix: prefix, Command: "PRIVMSG", Params: []string{"#c", "hello"}}, false, "hello"},
		{"tags over it", &ircv4.Message{Tags: tags(3 * limit), Prefix: prefix, Command: "PRIVMSG", Params: []string{"#c", "hello"}}, false, "hello"},
		{"tags and text over it", &ircv4.Message{Tags: tags(3 * limit), Prefix: prefix, Command: "PRIVMSG", Params: []string{"#c", strings.Repeat("é", 2*limit)}}, false, ""},
		{"no params", &ircv4.Message{Tags: tags(3 * limit), Prefix: prefix, Command: "AWAY"}, false, ""},
		{"no prefix", &ircv4.Message{Command: "NOTICE", Params: []string{"*", strings.Repeat("x", 2*limit)}}, false, ""},
	} {
		line := LineWithin(tc.msg, limit)
		if len(line) > limit {
			t.Errorf("%s: %d bytes, over %d", tc.name, len(line), limit)
		}
		if !utf8.ValidString(line) {
			t.Errorf("%s: not valid UTF-8", tc.name)
		}
		got, err := ParseLine(line)
		if err != nil {
			t.Errorf("%s: the result does not parse: %v", tc.name, err)
			continue
		}
		if got.Command != tc.msg.Command || len(got.Params) != len(tc.msg.Params) {
			t.Errorf("%s: came back as %s with %d params", tc.name, got.Command, len(got.Params))
		}
		if len(tc.msg.Params) > 1 && got.Params[0] != tc.msg.Params[0] {
			t.Errorf("%s: target %q", tc.name, got.Params[0])
		}
		if (len(got.Tags) > 0) != tc.wantTags {
			t.Errorf("%s: tags kept = %v, want %v", tc.name, len(got.Tags) > 0, tc.wantTags)
		}
		if keeps := KeepsTags(tc.msg, limit); keeps != (len(got.Tags) == len(tc.msg.Tags)) {
			t.Errorf("%s: KeepsTags = %v, but %d of %d tags came back", tc.name, keeps, len(got.Tags), len(tc.msg.Tags))
		}
		if tc.wantText != "" && got.Trailing() != tc.wantText {
			t.Errorf("%s: text %q, want %q", tc.name, got.Trailing(), tc.wantText)
		}
		if orig := tc.msg.Trailing(); len(tc.msg.Params) > 0 && !strings.HasPrefix(orig, got.Trailing()) {
			t.Errorf("%s: the text is not a prefix of the original", tc.name)
		}
	}
	// A line within the limit comes back as the library writes it.
	m := &ircv4.Message{Prefix: prefix, Command: "PRIVMSG", Params: []string{"#c", "hi there"}}
	if got := LineWithin(m, limit); got != m.String() {
		t.Errorf("short line changed: %q", got)
	}
}

// FuzzParseLine: every input either parses or is an error, and so does a
// parsed line that is written back and shortened, by LineWithin or at a byte
// count.
func FuzzParseLine(f *testing.F) {
	for _, seed := range []string{
		"", "@", "@ ", "@a ", "@a=b;c :n!u@h PRIVMSG #c :hi", ":", ": ", ":n ", "PING", "PING :",
		"@a=\\", "@=;= :: :", "\r\n", "@a \r\n", "@a  x", ":n!u@h PRIVMSG #c :\x01ACTION hi\x01",
	} {
		f.Add(seed, 16)
	}
	f.Fuzz(func(t *testing.T, line string, limit int) {
		msg, err := ParseLine(line)
		if err != nil {
			return
		}
		if limit < 0 || limit > 1<<16 {
			limit = 16
		}
		ParseLine(LineWithin(msg, limit))
		if written := msg.String(); len(written) > limit {
			ParseLine(written[:limit])
		}
	})
}
