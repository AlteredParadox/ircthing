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
	"bufio"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	ircv4 "gopkg.in/irc.v4"
)

// ParseLine parses one IRC line, from the wire or from the store. It is the
// only way this program parses a line. A line has to have a command, and
// gopkg.in/irc.v4 does not check that for itself in every case, so it is
// checked here first: a line that ends where its tags do gets the error the
// parser gives one whose tags have no separator at all.
//
// Message format: https://modern.ircdocs.horse/#message-format and
// https://ircv3.net/specs/extensions/message-tags (both fetched 2026-12-18):
// the tags part is optional, the command is not.
func ParseLine(line string) (*ircv4.Message, error) {
	if rest := strings.TrimRight(line, "\r\n"); strings.HasPrefix(rest, "@") {
		if sp := strings.IndexByte(rest, ' '); sp >= 0 && sp == len(rest)-1 {
			return nil, ircv4.ErrMissingDataAfterTags
		}
	}
	return ircv4.ParseMessage(line)
}

// lineReader reads server lines and parses them with ParseLine. It stands in
// for ircv4.Reader, which calls the library's parser directly.
type lineReader struct {
	br *bufio.Reader
	// debug, when set, is handed every line as read (IRCTHING_DEBUG_RAW).
	debug func(line string)
}

func newLineReader(r io.Reader) *lineReader {
	return &lineReader{br: bufio.NewReader(r)}
}

// ReadMessage returns the next message. Empty lines are skipped: they are
// valid and carry nothing. Any other line that does not parse is an error,
// which ends the connection like a read error does.
func (r *lineReader) ReadMessage() (*ircv4.Message, error) {
	for {
		line, err := r.br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		if r.debug != nil {
			r.debug(line)
		}
		msg, err := ParseLine(line)
		if errors.Is(err, ircv4.ErrZeroLengthMessage) {
			continue
		}
		return msg, err
	}
}

// LineWithin returns msg as a line of at most limit bytes, for keeping. A line
// over that is shortened where it can be and still be the same kind of
// line: its last parameter (the text of a message) is cut, so what is kept
// parses as what was received.
//
// When that is not enough the tags go as well. It takes a tags part of about
// twice the 8191 bytes the message-tags spec allows ("clients MAY ignore the
// message"; we keep what it said). What is over limit even then has a prefix
// and middle parameters that fill the limit by themselves, which no real
// line has; it is returned as it is, for the caller's own byte limit.
func LineWithin(msg *ircv4.Message, limit int) string {
	line := msg.String()
	if len(line) <= limit {
		return line
	}
	if line = cutLastParam(msg, len(line)-limit); len(line) <= limit {
		return line
	}
	// From here on KeepsTags is false.
	bare := msg.Copy()
	bare.Tags = nil
	if line = bare.String(); len(line) <= limit {
		return line
	}
	return cutLastParam(bare, len(line)-limit)
}

// KeepsTags reports whether LineWithin(msg, limit) still has msg's tags. A
// caller that acts on a tag, and will later read the kept line to see what
// it did, asks first.
func KeepsTags(msg *ircv4.Message, limit int) bool {
	line := msg.String()
	return len(line) <= limit || len(cutLastParam(msg, len(line)-limit)) <= limit
}

// cutLastParam is msg as a line with over bytes taken off the end of its
// last parameter, or all of it when it is shorter than that.
func cutLastParam(msg *ircv4.Message, over int) string {
	if len(msg.Params) == 0 {
		return msg.String()
	}
	c := msg.Copy()
	last := c.Params[len(c.Params)-1]
	keep := len(last) - over
	if keep < 0 {
		keep = 0
	}
	for keep > 0 && !utf8.RuneStart(last[keep]) {
		keep-- // not through the middle of a character
	}
	c.Params[len(c.Params)-1] = last[:keep]
	return c.String()
}
