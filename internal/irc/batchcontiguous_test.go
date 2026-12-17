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
	"context"
	"net"
	"strings"
	"testing"
	"time"

	ircv4 "gopkg.in/irc.v4"
)

// "Once a client has opened a batch, it MUST NOT send any messages that are
// not part of the batch, until it is closed" (client-batch). Servers enforce
// it — Ergo rejects the whole draft/multiline message when a PONG lands
// inside. With one line per SendInterval the batch used to stay open long
// enough for exactly that: the server's PING below arrives while the body
// would still be trickling out, and its PONG took the priority lane.
//
// The batch must reach the server contiguous and promptly, the PONG right
// after it, and the lines must still be charged to the flood bucket.
func TestManagerMultilineBatchIsContiguous(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := listen(t, ln)
	cfg := testCfg(ln.Addr().String())
	const interval = 300 * time.Millisecond
	cfg.SendBurst, cfg.SendInterval = 1, interval
	m := startManager(t, cfg)
	s := accept(t, conns)
	s.registerCaps("AlteredParadox", "batch message-tags draft/multiline=max-bytes=4096,max-lines=20")
	waitState(t, m, StateRegistered)
	// Let the registration lines' share of the bucket drain so the batch
	// open below is not itself delayed.
	time.Sleep(3 * interval)

	lines := []string{"one", "two", "three", "four", "five", "six"}
	start := time.Now()
	if err := m.SendMultiline("#go", lines, nil); err != nil {
		t.Fatal(err)
	}
	open := s.readCmd("BATCH")
	ref, ok := strings.CutPrefix(open.Param(0), "+")
	if !ok {
		t.Fatalf("first BATCH = %q, want an open", open.String())
	}
	// The server pings mid-batch.
	s.send("PING :mid-batch")

	var body []string
	for {
		msg := s.read()
		if msg.Command == "BATCH" && msg.Param(0) == "-"+ref {
			break
		}
		if msg.Command != "PRIVMSG" || msg.Tags["batch"] != ref {
			t.Fatalf("%q arrived inside the open batch (after %d of %d lines)", msg.String(), len(body), len(lines))
		}
		body = append(body, msg.Trailing())
	}
	took := time.Since(start)
	if strings.Join(body, ",") != strings.Join(lines, ",") {
		t.Fatalf("batch body = %v, want %v", body, lines)
	}
	// Paced, six lines and the close would take about seven intervals.
	if took > 3*interval {
		t.Fatalf("batch took %v to arrive; it must not be paced line by line (interval %v)", took, interval)
	}
	if pong := s.read(); pong.Command != "PONG" || pong.Trailing() != "mid-batch" {
		t.Fatalf("after the batch: %q, want the PONG", pong.String())
	}

	// The lines were charged to the bucket all the same: the next message
	// waits out the debt instead of following immediately.
	if err := m.Send(newMsg("PRIVMSG", "#go", "after")); err != nil {
		t.Fatal(err)
	}
	if got := s.readCmd("PRIVMSG").Trailing(); got != "after" {
		t.Fatalf("next message = %q", got)
	}
	if waited := time.Since(start); waited < 4*interval {
		t.Fatalf("the message after an 8-line batch went out after %v; the batch was not charged to the flood bucket", waited)
	}
}

// writeBatchBody's exits, driven directly: it stops after the batch's own
// close (leaving what follows queued), gives up cleanly on a queue that ran
// dry, and reports a dead connection or a failed write.
func TestWriteBatchBody(t *testing.T) {
	newM := func() *Manager {
		m, err := NewManager(Config{Addr: "irc.test:6667", Nick: "AlteredParadox", AllowPlaintext: true})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	body := func(m *Manager, ref string, lines ...string) {
		for _, l := range lines {
			m.out <- &ircv4.Message{Tags: ircv4.Tags{"batch": ref}, Command: "PRIVMSG", Params: []string{"#go", l}}
		}
	}
	tb := newTokenBucket(1, time.Hour) // any wait would hang the test
	var wrote []string
	record := func(msg *ircv4.Message, throttle bool) bool {
		if throttle {
			t.Fatalf("%q was throttled inside a batch", msg.String())
		}
		wrote = append(wrote, msg.Command+" "+msg.Params[len(msg.Params)-1])
		return true
	}

	// Stops at its own close; another batch's close and later lines stay put.
	m := newM()
	body(m, "b1", "one", "two")
	m.out <- newMsg("BATCH", "-other")
	m.out <- newMsg("BATCH", "-b1")
	m.out <- newMsg("PRIVMSG", "#go", "later")
	if !m.writeBatchBody(context.Background(), "b1", tb, record) {
		t.Fatal("complete batch reported a dead connection")
	}
	if got := strings.Join(wrote, "|"); got != "PRIVMSG one|PRIVMSG two|BATCH -other|BATCH -b1" {
		t.Fatalf("wrote %q", got)
	}
	if len(m.out) != 1 {
		t.Fatalf("%d messages left queued, want the one after the batch", len(m.out))
	}

	// A queue drained underneath us: nothing to wait for.
	wrote = nil
	m = newM()
	body(m, "b2", "only")
	if !m.writeBatchBody(context.Background(), "b2", tb, record) || len(wrote) != 1 {
		t.Fatalf("truncated batch: wrote %v", wrote)
	}

	// A canceled connection, and a failed write, end the writer.
	m = newM()
	body(m, "b3", "never")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// The select may take either ready case; with nothing queued only the
	// cancellation is ready.
	<-m.out
	if m.writeBatchBody(ctx, "b3", tb, record) {
		t.Fatal("canceled context not reported")
	}
	m = newM()
	body(m, "b4", "boom")
	if m.writeBatchBody(context.Background(), "b4", tb, func(*ircv4.Message, bool) bool { return false }) {
		t.Fatal("failed write not reported")
	}
}
