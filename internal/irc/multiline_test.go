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
	"reflect"
	"strconv"
	"strings"
	"testing"

	ircv4 "gopkg.in/irc.v4"
)

// runBatch feeds a script of lines through a multiline collector and
// returns any reconstructed messages plus which inputs were consumed.
func runBatch(t *testing.T, lines ...string) (emitted []*ircv4.Message, consumedCount int) {
	t.Helper()
	ml := newMultiline()
	for _, l := range lines {
		emit, consumed, err := ml.feed(ircv4.MustParseMessage(l))
		if err != nil {
			t.Fatalf("feed(%q): %v", l, err)
		}
		if consumed {
			consumedCount++
		}
		if emit != nil {
			emitted = append(emitted, emit)
		}
	}
	return emitted, consumedCount
}

func TestMultilineReconstruct(t *testing.T) {
	t.Run("newline-joined", func(t *testing.T) {
		emit, consumed := runBatch(t,
			"@msgid=m1;time=2026-07-15T00:00:00.000Z :alice!u@h BATCH +xyz draft/multiline #go",
			"@batch=xyz :alice!u@h PRIVMSG #go :first line",
			"@batch=xyz :alice!u@h PRIVMSG #go :second line",
			":alice!u@h BATCH -xyz",
		)
		if consumed != 4 {
			t.Fatalf("consumed %d of 4", consumed)
		}
		if len(emit) != 1 {
			t.Fatalf("emitted %d messages", len(emit))
		}
		m := emit[0]
		if m.Command != "PRIVMSG" || m.Param(0) != "#go" {
			t.Fatalf("reconstructed = %q", m.String())
		}
		if m.Trailing() != "first line\nsecond line" {
			t.Fatalf("body = %q", m.Trailing())
		}
		if m.Tags["msgid"] != "m1" || m.Prefix.Name != "alice" {
			t.Fatalf("lost msgid/prefix: %q", m.String())
		}
	})

	t.Run("concat tag joins without newline", func(t *testing.T) {
		emit, _ := runBatch(t,
			":a!u@h BATCH +c draft/multiline #go",
			"@batch=c :a!u@h PRIVMSG #go :hello ",
			"@batch=c;draft/multiline-concat :a!u@h PRIVMSG #go :world",
			":a!u@h BATCH -c",
		)
		if len(emit) != 1 || emit[0].Trailing() != "hello world" {
			t.Fatalf("concat body = %q", emit[0].Trailing())
		}
	})

	t.Run("notice batch keeps command", func(t *testing.T) {
		emit, _ := runBatch(t,
			":a!u@h BATCH +n draft/multiline #go",
			"@batch=n :a!u@h NOTICE #go :one",
			"@batch=n :a!u@h NOTICE #go :two",
			":a!u@h BATCH -n",
		)
		if emit[0].Command != "NOTICE" || emit[0].Trailing() != "one\ntwo" {
			t.Fatalf("notice = %q", emit[0].String())
		}
	})

	t.Run("single-line batch", func(t *testing.T) {
		emit, _ := runBatch(t,
			":a!u@h BATCH +s draft/multiline #go",
			"@batch=s :a!u@h PRIVMSG #go :solo",
			":a!u@h BATCH -s",
		)
		if len(emit) != 1 || emit[0].Trailing() != "solo" {
			t.Fatalf("solo = %q", emit[0].Trailing())
		}
	})

	t.Run("non-multiline batch is not consumed", func(t *testing.T) {
		_, consumed := runBatch(t,
			":srv BATCH +h chathistory #go",
			":srv BATCH -h",
		)
		if consumed != 0 {
			t.Fatalf("chathistory batch consumed %d lines", consumed)
		}
	})

	t.Run("empty batch emits nothing", func(t *testing.T) {
		emit, _ := runBatch(t,
			":a!u@h BATCH +e draft/multiline #go",
			":a!u@h BATCH -e",
		)
		if len(emit) != 0 {
			t.Fatalf("empty batch emitted %d", len(emit))
		}
	})

	t.Run("untagged messages pass through", func(t *testing.T) {
		ml := newMultiline()
		_, consumed, err := ml.feed(ircv4.MustParseMessage(":a!u@h PRIVMSG #go :normal"))
		if err != nil {
			t.Fatal(err)
		}
		if consumed {
			t.Fatal("normal message consumed")
		}
	})
}

func TestBuildMultilineBatch(t *testing.T) {
	msgs := buildMultilineBatch("r1", "#go", []string{"a", "b", "c"})
	got := make([]string, len(msgs))
	for i, m := range msgs {
		got[i] = m.String()
	}
	want := []string{
		"BATCH +r1 draft/multiline #go",
		"@batch=r1 PRIVMSG #go a",
		"@batch=r1 PRIVMSG #go b",
		"@batch=r1 PRIVMSG #go c",
		"BATCH -r1",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("batch wire:\n got %q\nwant %q", got, want)
	}
}

func TestValidateMultiline(t *testing.T) {
	long := strings.Repeat("x", 600)
	cases := []struct {
		name   string
		lines  []string
		lim    multilineLimits
		len    int
		prefix int    // our relayed ":nick!user@host " prefix length
		errSub string // "" = must pass
	}{
		{"within limits", []string{"a", "b"}, multilineLimits{maxLines: 4, maxBytes: 100}, 0, 0, ""},
		{"no limits advertised", []string{"a", "b", "c"}, multilineLimits{}, 0, 0, ""},
		{"too many lines", []string{"1", "2", "3"}, multilineLimits{maxLines: 2}, 0, 0, "at most 2 per message"},
		{"too many bytes", []string{"aaaa", "bbbb"}, multilineLimits{maxBytes: 8}, 0, 0, "at most 8 per multiline"},
		{"line over LINELEN default", []string{long}, multilineLimits{}, 0, 0, "line limit"},
		{"line fits larger LINELEN", []string{long}, multilineLimits{}, 1024, 0, ""},
		// 460 + the 45-byte batch framing = 505 fits the 512 limit on our
		// socket, but not once the server prepends a 60-byte source prefix
		// for the recipients (RFC 2812 §2.3 bounds the relayed line).
		{"line fits socket but not relayed with prefix", []string{strings.Repeat("y", 460)}, multilineLimits{}, 0, 60, "line limit"},
		{"line fits with prefix", []string{strings.Repeat("y", 400)}, multilineLimits{}, 0, 60, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateMultiline("#go", tc.lines, tc.lim, tc.len, tc.prefix)
			if tc.errSub == "" {
				if err != nil {
					t.Fatalf("validateMultiline: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.errSub) {
				t.Fatalf("err = %v, want containing %q", err, tc.errSub)
			}
		})
	}
}

func TestParseMultilineLimits(t *testing.T) {
	lim := parseMultilineLimits("max-bytes=4096,max-lines=24")
	if lim.maxBytes != 4096 || lim.maxLines != 24 {
		t.Fatalf("limits = %+v", lim)
	}
	if got := parseMultilineLimits(""); got.maxBytes != 0 || got.maxLines != 0 {
		t.Fatalf("empty = %+v", got)
	}
	if got := parseMultilineLimits("max-lines=10"); got.maxLines != 10 || got.maxBytes != 0 {
		t.Fatalf("partial = %+v", got)
	}
}

// A batch must never be enqueued partially: when the send queue lacks
// room for the whole batch, nothing goes out.
func TestSendAllAtomic(t *testing.T) {
	m, err := NewManager(Config{Addr: "x:1", Nick: "n", AllowPlaintext: true})
	if err != nil {
		t.Fatal(err)
	}
	m.registered.Store(true)

	// Fill the queue to 3 short of capacity; a 5-message batch (open +
	// 3 lines + close) must be rejected whole.
	for i := 0; i < cap(m.out)-3; i++ {
		if err := m.Send(newMsg("PING", "x")); err != nil {
			t.Fatal(err)
		}
	}
	before := len(m.out)
	if err := m.SendMultiline("#go", []string{"a", "b", "c"}, nil); err != ErrSendQueueFull {
		t.Fatalf("err = %v, want ErrSendQueueFull", err)
	}
	if len(m.out) != before {
		t.Fatalf("queue grew from %d to %d on a rejected batch", before, len(m.out))
	}
	// A batch that fits goes out complete.
	for i := 0; i < 2; i++ {
		<-m.out
	}
	if err := m.SendMultiline("#go", []string{"a", "b", "c"}, nil); err != nil {
		t.Fatal(err)
	}
	if len(m.out) != before+3 { // drained 2, added 5
		t.Fatalf("queue = %d, want %d", len(m.out), before+3)
	}
}

// Ordinary sends validate against LINELEN too — a 32 KiB single line
// must not be acknowledged and then truncated/rejected by the server.
func TestSendChecksLineLength(t *testing.T) {
	m, err := NewManager(Config{Addr: "x:1", Nick: "n", AllowPlaintext: true})
	if err != nil {
		t.Fatal(err)
	}
	m.registered.Store(true)

	long := strings.Repeat("x", 600)
	err = m.Send(&ircv4.Message{Command: "PRIVMSG", Params: []string{"#go", long}})
	if err == nil || !strings.Contains(err.Error(), "limit is 512") {
		t.Fatalf("oversized send: err = %v, want line-length error", err)
	}
	if len(m.out) != 0 {
		t.Fatalf("oversized line was queued")
	}
	// Within the default limit: fine.
	if err := m.Send(&ircv4.Message{Command: "PRIVMSG", Params: []string{"#go", "hello"}}); err != nil {
		t.Fatal(err)
	}
	// A larger advertised LINELEN admits the long line; the batch tag
	// does not count against it.
	m.isup.handle(ircv4.MustParseMessage(":srv 005 n LINELEN=1024 :are supported by this server"))
	if err := m.Send(&ircv4.Message{Tags: ircv4.Tags{"batch": "x"}, Command: "PRIVMSG", Params: []string{"#go", long}}); err != nil {
		t.Fatalf("send within LINELEN=1024: %v", err)
	}
}

// Framing bytes in any client-supplied field are rejected centrally, so
// a crafted parameter cannot inject extra IRC protocol lines regardless
// of handler-level checks.
func TestSendRejectsFramingBytes(t *testing.T) {
	m, err := NewManager(Config{Addr: "x:1", Nick: "n", AllowPlaintext: true})
	if err != nil {
		t.Fatal(err)
	}
	m.registered.Store(true)

	cases := []*ircv4.Message{
		{Command: "PRIVMSG", Params: []string{"#chan\r\nOPER name pass", "hi"}},
		{Command: "PRIVMSG", Params: []string{"#chan", "line one\r\nPRIVMSG #x :two"}},
		{Command: "PRIVMSG", Params: []string{"#chan", "bare\rcr"}},
		{Command: "PRIVMSG", Params: []string{"#chan", "nul\x00byte"}},
		{Command: "PRIVMSG", Tags: ircv4.Tags{"k": "v\r\nx"}, Params: []string{"#chan", "hi"}},
		// A space in a non-trailing param would be re-parsed as a boundary.
		{Command: "MODE", Params: []string{"#chan +o victim\r\nJOIN #evil", "x"}},
		{Command: "MODE", Params: []string{"#chan +o extra-arg", "final"}},
		// A non-trailing param that begins with ':' (or is empty) would be
		// re-parsed by the receiver as the trailing arg, swallowing the rest.
		{Command: "NOTICE", Params: []string{":evil", "\x01VERSION x\x01"}},
		{Command: "WHO", Params: []string{":#chan", "%tnfa,1"}},
		{Command: "PRIVMSG", Params: []string{"", "hi"}},
	}
	for i, msg := range cases {
		if err := m.Send(msg); err != ErrUnsafeFraming {
			t.Fatalf("case %d: err = %v, want ErrUnsafeFraming", i, err)
		}
	}
	if len(m.out) != 0 {
		t.Fatalf("an unsafe message was queued")
	}
	// A clean message still goes through.
	if err := m.Send(&ircv4.Message{Command: "PRIVMSG", Params: []string{"#chan", "hello"}}); err != nil {
		t.Fatal(err)
	}
}

func TestMultilineIncomingLimits(t *testing.T) {
	t.Run("too many open batches", func(t *testing.T) {
		ml := newMultiline()
		for i := 0; i < maxOpenMLBatches; i++ {
			ref := "b" + strconv.Itoa(i)
			if _, _, err := ml.feed(ircv4.MustParseMessage(":s BATCH +" + ref + " draft/multiline #go")); err != nil {
				t.Fatalf("batch %d: %v", i, err)
			}
		}
		_, consumed, err := ml.feed(ircv4.MustParseMessage(":s BATCH +over draft/multiline #go"))
		if err == nil || !consumed {
			t.Fatalf("over-limit open: consumed=%v err=%v, want consumed + error", consumed, err)
		}
	})

	t.Run("too many lines", func(t *testing.T) {
		ml := newMultiline()
		ml.feed(ircv4.MustParseMessage(":s BATCH +r draft/multiline #go"))
		var err error
		for i := 0; i <= maxMLBatchLines; i++ {
			_, _, err = ml.feed(ircv4.MustParseMessage("@batch=r :a!u@h PRIVMSG #go :x"))
			if err != nil {
				break
			}
		}
		if err == nil {
			t.Fatal("no error after exceeding the line ceiling")
		}
	})

	t.Run("too many bytes", func(t *testing.T) {
		ml := newMultiline()
		ml.feed(ircv4.MustParseMessage(":s BATCH +r draft/multiline #go"))
		chunk := "@batch=r;draft/multiline-concat :a!u@h PRIVMSG #go :" + strings.Repeat("y", 400)
		var err error
		for i := 0; i < maxMLBatchBytes/400+2; i++ {
			_, _, err = ml.feed(ircv4.MustParseMessage(chunk))
			if err != nil {
				break
			}
		}
		if err == nil {
			t.Fatal("no error after exceeding the byte ceiling")
		}
	})

	t.Run("a normal batch is unaffected", func(t *testing.T) {
		emitted, _ := runBatch(t,
			":a!u@h BATCH +e draft/multiline #go",
			"@batch=e :a!u@h PRIVMSG #go :one",
			"@batch=e :a!u@h PRIVMSG #go :two",
			":a!u@h BATCH -e",
		)
		if len(emitted) != 1 || emitted[0].Trailing() != "one\ntwo" {
			t.Fatalf("normal batch = %+v", emitted)
		}
	})
}

// A server opening chathistory batches without closing them is torn
// down rather than growing the tracking map without bound.
func TestChathistoryBatchCap(t *testing.T) {
	batches := make(map[string]bool)
	var err error
	for i := 0; i <= maxOpenHistBatches; i++ {
		m := ircv4.MustParseMessage(":srv BATCH +h" + strconv.Itoa(i) + " chathistory #go")
		if err = trackChathistoryBatch(m, batches); err != nil {
			break
		}
	}
	if err == nil {
		t.Fatal("no error after exceeding the chathistory batch cap")
	}
	if len(batches) > maxOpenHistBatches {
		t.Fatalf("map = %d, want <= %d", len(batches), maxOpenHistBatches)
	}
	// A close frees a slot.
	batches2 := map[string]bool{"a": true}
	if err := trackChathistoryBatch(ircv4.MustParseMessage(":srv BATCH -a"), batches2); err != nil {
		t.Fatal(err)
	}
	if len(batches2) != 0 {
		t.Fatalf("close did not free the slot: %v", batches2)
	}
}
