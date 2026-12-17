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
	// waits out the debt instead of following immediately — and a server
	// PING during that wait is still answered at once, ahead of it.
	if err := m.Send(newMsg("PRIVMSG", "#go", "after")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(interval / 2) // the writer is now waiting for the slot
	pinged := time.Now()
	s.send("PING :during-debt")
	if pong := s.read(); pong.Command != "PONG" || pong.Trailing() != "during-debt" {
		t.Fatalf("during the debt wait: %q, want the PONG before the waiting message", pong.String())
	}
	if d := time.Since(pinged); d > interval {
		t.Fatalf("the PONG took %v while a message waited out the batch's debt", d)
	}
	if got := s.readCmd("PRIVMSG").Trailing(); got != "after" {
		t.Fatalf("next message = %q", got)
	}
	if waited := time.Since(start); waited < 4*interval {
		t.Fatalf("the message after an 8-line batch went out after %v; the batch was not charged to the flood bucket", waited)
	}
}

// writeBatchBody, driven directly. Success means the batch's own close was
// written — never merely that the queue was empty for a moment.
func TestWriteBatchBody(t *testing.T) {
	newM := func() *Manager {
		m, err := NewManager(Config{Addr: "irc.test:6667", Nick: "AlteredParadox", AllowPlaintext: true})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	line := func(ref, text string) *ircv4.Message {
		return &ircv4.Message{Tags: ircv4.Tags{"batch": ref}, Command: "PRIVMSG", Params: []string{"#go", text}}
	}
	tb := newTokenBucket(1, time.Hour) // a real wait here would hang the test
	run := func(m *Manager, ctx context.Context, ref string, emit func(*ircv4.Message) bool) (ok bool, wrote []string, cause error) {
		cctx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		if emit == nil {
			emit = func(msg *ircv4.Message) bool {
				wrote = append(wrote, msg.Command+" "+msg.Params[len(msg.Params)-1])
				return true
			}
		}
		ok = m.writeBatchBody(cctx, cancel, ref, tb, emit)
		return ok, wrote, context.Cause(cctx)
	}

	// Stops at its own close; another batch's close and later lines stay put.
	m := newM()
	m.out <- line("b1", "one")
	m.out <- line("b1", "two")
	m.out <- newMsg("BATCH", "-other")
	m.out <- newMsg("BATCH", "-b1")
	m.out <- newMsg("PRIVMSG", "#go", "later")
	ok, wrote, _ := run(m, context.Background(), "b1", nil)
	if !ok || strings.Join(wrote, "|") != "PRIVMSG one|PRIVMSG two|BATCH -other|BATCH -b1" {
		t.Fatalf("ok=%v wrote %q", ok, wrote)
	}
	if len(m.out) != 1 {
		t.Fatalf("%d messages left queued, want the one after the batch", len(m.out))
	}

	// The writer outran the producer: the queue is empty for a moment, but
	// the rest of the batch is on its way. It must be waited for, not taken
	// as the end — or the next PONG would land inside the open batch.
	m = newM()
	m.out <- line("b2", "first")
	go func() {
		time.Sleep(30 * time.Millisecond)
		m.out <- line("b2", "late")
		m.out <- newMsg("BATCH", "-b2")
	}()
	ok, wrote, _ = run(m, context.Background(), "b2", nil)
	if !ok || strings.Join(wrote, "|") != "PRIVMSG first|PRIVMSG late|BATCH -b2" {
		t.Fatalf("late producer: ok=%v wrote %q, want the whole batch through its close", ok, wrote)
	}

	// A batch whose close never comes cannot be finished: the connection is
	// torn down (with a cause) rather than returned to normal traffic.
	saved := batchStallTimeout
	batchStallTimeout = 40 * time.Millisecond
	defer func() { batchStallTimeout = saved }()
	m = newM()
	m.out <- line("b3", "only")
	ok, wrote, cause := run(m, context.Background(), "b3", nil)
	if ok || len(wrote) != 1 || cause == nil {
		t.Fatalf("unfinished batch: ok=%v wrote=%v cause=%v, want failure with a cause", ok, wrote, cause)
	}

	// The timeout is on the wait for the next line, not on the batch: slow
	// writes of a fully queued batch add up to far more than the timeout
	// and it still goes out whole.
	m = newM()
	for _, text := range []string{"a", "b", "c", "d"} {
		m.out <- line("b4", text)
	}
	m.out <- newMsg("BATCH", "-b4")
	var slow []string
	ok, _, cause = run(m, context.Background(), "b4", func(msg *ircv4.Message) bool {
		time.Sleep(25 * time.Millisecond) // 5 writes x 25ms against a 40ms timeout
		slow = append(slow, msg.Params[len(msg.Params)-1])
		return true
	})
	if !ok || strings.Join(slow, "|") != "a|b|c|d|-b4" {
		t.Fatalf("slow writes: ok=%v wrote=%q cause=%v, want the whole batch", ok, slow, cause)
	}

	// A canceled connection, and a failed write, end the writer.
	m = newM()
	ctx, cancelCtx := context.WithCancel(context.Background())
	cancelCtx()
	if ok, _, _ := run(m, ctx, "b4", nil); ok {
		t.Fatal("canceled context not reported")
	}
	m = newM()
	m.out <- line("b5", "boom")
	if ok, _, _ := run(m, context.Background(), "b5", func(*ircv4.Message) bool { return false }); ok {
		t.Fatal("failed write not reported")
	}
}

// waitSlot keeps the urgent lane served while a throttled message waits for
// its slot. After a batch that wait is the whole accumulated debt — minutes
// for a large one — and a server PING in that time must still be answered.
func TestWaitSlotServesUrgentLines(t *testing.T) {
	tb := newTokenBucket(1, 150*time.Millisecond)
	now := time.Now()
	for i := 0; i < 4; i++ {
		tb.reserve(now) // debt: the next slot is about half a second away
	}
	urgent := make(chan *ircv4.Message, 2)
	urgent <- newMsg("PONG", "one")
	go func() {
		time.Sleep(60 * time.Millisecond)
		urgent <- newMsg("PONG", "two")
	}()
	var wrote []string
	var at []time.Duration
	start := time.Now()
	ok := waitSlot(context.Background(), tb, urgent, func(msg *ircv4.Message) bool {
		wrote = append(wrote, msg.Params[0])
		at = append(at, time.Since(start))
		return true
	})
	waited := time.Since(start)
	if !ok || strings.Join(wrote, ",") != "one,two" {
		t.Fatalf("ok=%v wrote %v, want both PONGs written during the wait", ok, wrote)
	}
	if at[1] > 300*time.Millisecond || waited < 400*time.Millisecond {
		t.Fatalf("second PONG at %v, slot after %v: the PONG must go out during the wait, not after it", at[1], waited)
	}
	// A dead connection, or a failed urgent write, ends the wait.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if waitSlot(ctx, tb, urgent, func(*ircv4.Message) bool { return true }) {
		t.Fatal("canceled context not reported")
	}
	urgent <- newMsg("PONG", "three")
	if waitSlot(context.Background(), tb, urgent, func(*ircv4.Message) bool { return false }) {
		t.Fatal("failed urgent write not reported")
	}
}

// Our own keepalive PING goes out on the urgent lane. After a large batch
// the flood bucket is far in debt and the throttled lanes do not move for
// minutes; a probe queued there would still be waiting when PingTimeout —
// which starts the moment it is queued — declared a healthy connection dead.
func TestKeepalivePingUsesTheUrgentLane(t *testing.T) {
	m, err := NewManager(Config{Addr: "irc.test:6667", Nick: "AlteredParadox", AllowPlaintext: true})
	if err != nil {
		t.Fatal(err)
	}
	m.cfg.PingInterval = 20 * time.Millisecond
	m.cfg.PingTimeout = 300 * time.Millisecond
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	cctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	blr := newBoundedLineReader(client)
	throttled := 0
	lc := &liveConn{
		conn: client, cctx: cctx, r: ircv4.NewReader(blr), blr: blr,
		urgent:   make(chan *ircv4.Message, 8),
		internal: make(chan *ircv4.Message, 8),
		send: func(msgs []*ircv4.Message) error {
			throttled += len(msgs)
			return nil
		},
	}
	// The server says nothing until it sees the probe, then answers it.
	go func() {
		probe := <-lc.urgent
		if probe.Command == "PING" {
			server.Write([]byte(":srv PONG srv :keepalive\r\n"))
		}
	}()
	in, err := m.readMessage(lc)
	if err != nil || in.Command != "PONG" {
		t.Fatalf("readMessage = %v, %v; want the PONG that answers our probe", in, err)
	}
	if throttled != 0 || len(lc.internal) != 0 {
		t.Fatalf("the keepalive went through a throttled lane (%d sent, %d queued)", throttled, len(lc.internal))
	}
}
