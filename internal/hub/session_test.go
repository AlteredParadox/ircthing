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
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"ircthing/internal/irc"
	"ircthing/internal/store"

	ircv4 "gopkg.in/irc.v4"
)

func newTestHub(t *testing.T) *Hub {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return New(st)
}

// recv waits for the next envelope of the given type, failing on anything
// else (except when skip lists types to pass over).
func recv(t *testing.T, s *Session, wantType string, skip ...string) Envelope {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case queued := <-s.Outbound():
			var env Envelope
			if err := json.Unmarshal(queued.Data, &env); err != nil {
				queued.Release()
				t.Fatalf("decode queued frame: %v", err)
			}
			queued.Release()
			if env.Type == wantType {
				return env
			}
			skipped := false
			for _, sk := range skip {
				if env.Type == sk {
					skipped = true
				}
			}
			if !skipped {
				t.Fatalf("got envelope type %q, want %q", env.Type, wantType)
			}
		case <-timeout:
			t.Fatalf("timed out waiting for %q envelope", wantType)
		}
	}
}

// expectSilence asserts no envelope arrives (for ignored inputs).
func expectSilence(t *testing.T, s *Session) {
	t.Helper()
	select {
	case queued := <-s.Outbound():
		var env Envelope
		_ = json.Unmarshal(queued.Data, &env)
		queued.Release()
		t.Fatalf("unexpected envelope: %+v", env)
	case <-time.After(50 * time.Millisecond):
	}
}

func decode[T any](t *testing.T, env Envelope) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(env.Data, &v); err != nil {
		t.Fatalf("decode %q data: %v", env.Type, err)
	}
	return v
}

func request(t *testing.T, typ string, seq int64, data any) Envelope {
	t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return Envelope{V: ProtocolVersion, Type: typ, Seq: seq, Data: raw}
}

func seedHub(t *testing.T, h *Hub, n int) []store.Message {
	t.Helper()
	msgs := make([]store.Message, 0, n)
	for i := 1; i <= n; i++ {
		m, err := h.store.Append(context.Background(), "libera", "#go", store.Message{
			Time:    time.UnixMilli(int64(i) * 1000),
			MsgID:   fmt.Sprintf("id%d", i),
			Sender:  "alice",
			Command: "PRIVMSG",
			Raw:     fmt.Sprintf("msg %d", i),
		})
		if err != nil {
			t.Fatal(err)
		}
		msgs = append(msgs, m)
	}
	return msgs
}

func TestSessionHistoryPaging(t *testing.T) {
	cases := []struct {
		name    string
		req     HistoryReq
		want    []string // expected Raw fields, ascending
		errCode string
	}{
		{
			name: "latest by default",
			req:  HistoryReq{Network: "libera", Buffer: "#go", Limit: 3},
			want: []string{"msg 8", "msg 9", "msg 10"},
		},
		{
			name: "before cursor",
			req:  HistoryReq{Network: "libera", Buffer: "#go", Before: &Cursor{TS: 5000, ID: 5}, Limit: 2},
			want: []string{"msg 3", "msg 4"},
		},
		{
			name: "after cursor",
			req:  HistoryReq{Network: "libera", Buffer: "#go", After: &Cursor{TS: 8000, ID: 8}, Limit: 5},
			want: []string{"msg 9", "msg 10"},
		},
		{
			name: "before msgid",
			req:  HistoryReq{Network: "libera", Buffer: "#go", BeforeMsgID: "id4", Limit: 2},
			want: []string{"msg 2", "msg 3"},
		},
		{
			name: "after msgid",
			req:  HistoryReq{Network: "libera", Buffer: "#go", AfterMsgID: "id9", Limit: 5},
			want: []string{"msg 10"},
		},
		{
			name: "empty buffer yields empty page",
			req:  HistoryReq{Network: "libera", Buffer: "#empty", Limit: 5},
			want: []string{},
		},
		{
			name:    "unknown msgid errors",
			req:     HistoryReq{Network: "libera", Buffer: "#go", BeforeMsgID: "nope"},
			errCode: "unknown_msgid",
		},
		{
			name:    "missing buffer errors",
			req:     HistoryReq{Network: "libera"},
			errCode: "bad_request",
		},
	}

	h := newTestHub(t)
	seedHub(t, h, 10)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := h.NewSession()
			defer s.Close()
			s.Handle(context.Background(), request(t, "get_history", 7, tc.req))

			if tc.errCode != "" {
				env := recv(t, s, "error")
				if env.Seq != 7 {
					t.Fatalf("error seq = %d, want 7", env.Seq)
				}
				if got := decode[ErrorData](t, env); got.Code != tc.errCode {
					t.Fatalf("error code = %q, want %q", got.Code, tc.errCode)
				}
				return
			}
			env := recv(t, s, "history")
			if env.Seq != 7 {
				t.Fatalf("history seq = %d, want 7", env.Seq)
			}
			page := decode[HistoryData](t, env)
			if len(page.Messages) != len(tc.want) {
				t.Fatalf("page size = %d, want %d (%+v)", len(page.Messages), len(tc.want), page.Messages)
			}
			for i, m := range page.Messages {
				if m.Raw != tc.want[i] {
					t.Fatalf("message %d = %q, want %q", i, m.Raw, tc.want[i])
				}
				if m.Network != "libera" || m.Buffer != "#go" {
					t.Fatalf("message %d misrouted: %+v", i, m)
				}
			}
		})
	}
}

func TestSessionQueueByteBudgetsReleaseExactlyOnce(t *testing.T) {
	h := newTestHub(t)
	h.sessionQueueBytes = 256
	h.hubQueueBytes = 384
	s := h.NewSession()
	qenv := envelope("event", 0, strings.Repeat("x", 80))
	s.push(qenv)
	queued := <-s.Outbound()
	if s.queuedBytes.Load() == 0 || h.queuedBytes.Load() == 0 {
		t.Fatal("enqueue did not reserve bytes")
	}
	queued.Release()
	queued.Release()
	if got := s.queuedBytes.Load(); got != 0 {
		t.Fatalf("session bytes after duplicate release = %d", got)
	}
	if got := h.queuedBytes.Load(); got != 0 {
		t.Fatalf("hub bytes after duplicate release = %d", got)
	}
	s.Close()
}

func TestSessionQueuesFinalFrameAndBroadcastSharesEncoding(t *testing.T) {
	h := newTestHub(t)
	a := h.NewSession()
	b := h.NewSession()
	defer a.Close()
	defer b.Close()
	env := envelope("event", 0, map[string]string{"text": "hello"})
	want, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	h.broadcast(env)
	qa, qb := <-a.Outbound(), <-b.Outbound()
	defer qa.Release()
	defer qb.Release()
	if string(qa.Data) != string(want) || string(qb.Data) != string(want) {
		t.Fatalf("queued frame differs from final JSON: a=%q b=%q want=%q", qa.Data, qb.Data, want)
	}
	if len(qa.Data) > 0 && &qa.Data[0] != &qb.Data[0] {
		t.Fatal("broadcast recipients did not share the immutable frame encoding")
	}
	if got := a.queuedBytes.Load(); got != int64(len(want)) {
		t.Fatalf("exact reservation = %d, want %d", got, len(want))
	}
}

func TestSessionDisconnectCannotRacePostDrainEnqueue(t *testing.T) {
	h := newTestHub(t)
	h.sessionQueueBytes = 1 << 20
	h.hubQueueBytes = 1 << 20
	s := h.NewSession()
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			s.push(envelope("event", 0, "payload"))
		}()
	}
	close(start)
	s.Close()
	wg.Wait()
	if got := s.queuedBytes.Load(); got != 0 {
		t.Fatalf("session reservation leaked after close race: %d", got)
	}
	if got := h.queuedBytes.Load(); got != 0 {
		t.Fatalf("hub reservation leaked after close race: %d", got)
	}
}

func TestHistoryPayloadByteCapAndContinuation(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()
	raw := strings.Repeat("\x01", 16<<10)
	for i := 0; i < 80; i++ {
		if _, err := h.store.Append(ctx, "libera", "#big", store.Message{
			Time: time.UnixMilli(int64(i + 1)), Sender: "alice", Command: "PRIVMSG", Raw: raw,
		}); err != nil {
			t.Fatal(err)
		}
	}
	s := h.NewSession()
	defer s.Close()
	s.Handle(ctx, request(t, "get_history", 1, HistoryReq{Network: "libera", Buffer: "#big", Limit: 500}))
	env := recv(t, s, "history")
	if len(env.Data) > maxHistoryPayloadBytes {
		t.Fatalf("history payload = %d bytes, cap %d", len(env.Data), maxHistoryPayloadBytes)
	}
	page := decode[HistoryData](t, env)
	if !page.HasMore || len(page.Messages) == 0 || len(page.Messages) >= maxHistoryMessages {
		t.Fatalf("bounded page = %d messages, has_more=%v", len(page.Messages), page.HasMore)
	}
	oldest := page.Messages[0]
	s.Handle(ctx, request(t, "get_history", 2, HistoryReq{
		Network: "libera", Buffer: "#big", Before: &Cursor{TS: oldest.Time, ID: oldest.ID}, Limit: 500,
	}))
	older := decode[HistoryData](t, recv(t, s, "history"))
	if len(older.Messages) == 0 {
		t.Fatal("continuation page was empty")
	}
	if tail := older.Messages[len(older.Messages)-1]; tail.ID+1 != oldest.ID {
		t.Fatalf("byte-capped pages left a gap: older tail=%+v, first=%+v", tail, oldest)
	}
}

func TestSessionSearch(t *testing.T) {
	h := newTestHub(t)
	ctxb := context.Background()
	seed := func(network, target string, tsMs int64, text string) {
		if _, err := h.store.Append(ctxb, network, target, store.Message{
			Time:    time.UnixMilli(tsMs),
			Sender:  "alice",
			Command: "PRIVMSG",
			Raw:     "@msgid=x" + text + " :alice!u@h PRIVMSG " + target + " :" + text,
			Text:    text,
		}); err != nil {
			t.Fatal(err)
		}
	}
	seed("libera", "#go", 1000, "hello world")
	seed("libera", "#go", 2000, "goodbye world")
	seed("libera", "#rust", 3000, "world of rust")

	s := h.NewSession()
	defer s.Close()

	// Broad search across buffers, newest first.
	s.Handle(ctxb, request(t, "search", 4, SearchReq{Query: "world"}))
	env := recv(t, s, "search_results")
	if env.Seq != 4 {
		t.Fatalf("seq = %d", env.Seq)
	}
	data := decode[SearchData](t, env)
	if data.Query != "world" || len(data.Messages) != 3 {
		t.Fatalf("results = %+v", data)
	}
	if data.Messages[0].Buffer != "#rust" || data.Messages[0].Network != "libera" {
		t.Fatalf("first result misrouted: %+v", data.Messages[0])
	}

	// Scoped + multi-term.
	s.Handle(ctxb, request(t, "search", 5, SearchReq{Query: "goodbye world", Network: "libera", Buffer: "#go"}))
	data = decode[SearchData](t, recv(t, s, "search_results"))
	if len(data.Messages) != 1 || data.Messages[0].Raw == "" {
		t.Fatalf("scoped search = %+v", data.Messages)
	}

	// Empty query is a bad request, not a crash.
	s.Handle(ctxb, request(t, "search", 6, SearchReq{Query: "   "}))
	if got := decode[ErrorData](t, recv(t, s, "error")); got.Code != "bad_request" {
		t.Fatalf("empty query code = %q", got.Code)
	}
}

func TestSessionSearchBoundsQueryAndEncodedResponse(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()
	// Control bytes expand sixfold in JSON, exercising the encoded-byte cap
	// well before the count cap.
	raw := strings.Repeat("\x01", 16<<10)
	for i := 0; i < maxSearchMessages+8; i++ {
		if _, err := h.store.Append(ctx, "libera", "#big", store.Message{
			Time: time.UnixMilli(int64(i + 1)), Sender: "alice", Command: "PRIVMSG",
			Raw: raw, Text: "needle",
		}); err != nil {
			t.Fatal(err)
		}
	}
	s := h.NewSession()
	defer s.Close()
	s.Handle(ctx, request(t, "search", 1, SearchReq{Query: "needle", Limit: 500}))
	env := recv(t, s, "search_results")
	if len(env.Data) > maxHistoryPayloadBytes {
		t.Fatalf("search payload = %d, cap %d", len(env.Data), maxHistoryPayloadBytes)
	}
	got := decode[SearchData](t, env)
	if !got.HasMore || len(got.Messages) == 0 || len(got.Messages) >= maxSearchMessages {
		t.Fatalf("bounded search = %d results, has_more=%v", len(got.Messages), got.HasMore)
	}

	s.Handle(ctx, request(t, "search", 2, SearchReq{Query: strings.Repeat("x", maxSearchQueryBytes+1)}))
	if got := decode[ErrorData](t, recv(t, s, "error")); got.Code != "bad_request" {
		t.Fatalf("oversized query code = %q", got.Code)
	}
	s.Handle(ctx, request(t, "search", 3, SearchReq{Query: strings.Repeat("x ", maxSearchTerms+1)}))
	if got := decode[ErrorData](t, recv(t, s, "error")); got.Code != "bad_request" {
		t.Fatalf("too-many-terms code = %q", got.Code)
	}
}

func TestSessionGetHistoryAround(t *testing.T) {
	h := newTestHub(t)
	seedHub(t, h, 10) // msgs 1..10 at ts 1000..10000
	s := h.NewSession()
	defer s.Close()

	s.Handle(context.Background(), request(t, "get_history", 8, HistoryReq{
		Network: "libera", Buffer: "#go", Around: &Cursor{TS: 5000, ID: 5}, Limit: 4,
	}))
	page := decode[HistoryData](t, recv(t, s, "history"))
	if len(page.Messages) != 4 {
		t.Fatalf("around page size = %d", len(page.Messages))
	}
	// Centered on msg 5: 3,4,5,6.
	if page.Messages[0].Raw != "msg 3" || page.Messages[3].Raw != "msg 6" {
		t.Fatalf("around window = %v", func() []string {
			out := make([]string, len(page.Messages))
			for i, m := range page.Messages {
				out[i] = m.Raw
			}
			return out
		}())
	}
}

func TestSessionReadMarkers(t *testing.T) {
	h := newTestHub(t)
	a := h.NewSession()
	defer a.Close()
	b := h.NewSession()
	defer b.Close()
	ctx := context.Background()

	// Markers never create buffers: #go needs a stored message first.
	if _, err := h.store.Append(ctx, "libera", "#go", store.Message{
		Time: time.UnixMilli(1752570009999), Sender: "a", Command: "PRIVMSG", Raw: ":a PRIVMSG #go :hi",
	}); err != nil {
		t.Fatal(err)
	}

	// Unset marker reads as 0.
	a.Handle(ctx, request(t, "get_read_marker", 1, MarkerRef{Network: "libera", Buffer: "#go"}))
	if got := decode[MarkerData](t, recv(t, a, "read_marker")); got.Time != 0 {
		t.Fatalf("unset marker = %d, want 0", got.Time)
	}

	// Setting responds to the requester (seq-tagged) and pushes to the
	// other session (no seq).
	a.Handle(ctx, request(t, "set_read_marker", 2, SetMarkerData{Network: "libera", Buffer: "#go", Time: 9000}))
	resp := recv(t, a, "read_marker")
	if resp.Seq != 2 {
		t.Fatalf("response seq = %d, want 2", resp.Seq)
	}
	if got := decode[MarkerData](t, resp); got.Time != 9000 {
		t.Fatalf("marker = %d, want 9000", got.Time)
	}
	push := recv(t, b, "read_marker")
	if push.Seq != 0 {
		t.Fatalf("push seq = %d, want 0", push.Seq)
	}
	if got := decode[MarkerData](t, push); got.Time != 9000 || got.Buffer != "#go" {
		t.Fatalf("push data = %+v", got)
	}

	// A regressing set returns the authoritative (newer) value.
	b.Handle(ctx, request(t, "set_read_marker", 3, SetMarkerData{Network: "libera", Buffer: "#go", Time: 5000}))
	if got := decode[MarkerData](t, recv(t, b, "read_marker")); got.Time != 9000 {
		t.Fatalf("regressed marker reported %d, want authoritative 9000", got.Time)
	}
}

func TestSessionSend(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")

	a := h.NewSession()
	defer a.Close()
	b := h.NewSession()
	defer b.Close()

	a.Handle(ctx, request(t, "send", 5, SendData{Network: "libera", Target: "#go", Text: "one\ntwo"}))

	// Both lines hit the IRC connection...
	deadline := time.Now().Add(5 * time.Second)
	for len(conn.sentMsgs()) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("sent %d messages, want 2", len(conn.sentMsgs()))
		}
		time.Sleep(5 * time.Millisecond)
	}
	sent := conn.sentMsgs()
	if sent[0].Command != "PRIVMSG" || sent[0].Param(0) != "#go" || sent[0].Trailing() != "one" {
		t.Fatalf("first sent = %q", sent[0].String())
	}

	// ...the sender gets events plus the ack, the other session events.
	ev := decode[EventData](t, recv(t, a, "event"))
	if ev.Sender != "AlteredParadox" || ev.Buffer != "#go" {
		t.Fatalf("own message event = %+v", ev)
	}
	recv(t, a, "ok", "event")
	recv(t, b, "event")

	// Both messages were persisted.
	msgs, err := h.store.Latest(ctx, "libera", "#go", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[0].Sender != "AlteredParadox" {
		t.Fatalf("persisted: %+v", msgs)
	}

	// Unknown network fails cleanly.
	a.Handle(ctx, request(t, "send", 6, SendData{Network: "ghost", Target: "#go", Text: "x"}))
	if got := decode[ErrorData](t, recv(t, a, "error")); got.Code != "unknown_network" {
		t.Fatalf("error code = %q", got.Code)
	}

	// The synthetic server buffer takes commands only: a send to "*" is
	// refused and never reaches the wire.
	before := len(conn.sentMsgs())
	a.Handle(ctx, request(t, "send", 7, SendData{Network: "libera", Target: "*", Text: "x"}))
	if got := decode[ErrorData](t, recv(t, a, "error")); got.Code != "bad_request" {
		t.Fatalf("send to server buffer: error code = %q, want bad_request", got.Code)
	}
	if after := len(conn.sentMsgs()); after != before {
		t.Fatalf("send to server buffer put %d messages on the wire", after-before)
	}
}

// A STATUSMSG send ("/msg @#chan") on a no-echo-message network must be
// persisted under the bare channel buffer, matching the echo/replay path
// (directTarget) — not a phantom "@#chan" buffer.
func TestSessionSendStatusMsgFilesUnderChannel(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")

	a := h.NewSession()
	defer a.Close()

	a.Handle(ctx, request(t, "send", 5, SendData{Network: "libera", Target: "@#go", Text: "ops only"}))

	// The wire target keeps the STATUSMSG prefix.
	deadline := time.Now().Add(5 * time.Second)
	for len(conn.sentMsgs()) < 1 {
		if time.Now().After(deadline) {
			t.Fatal("message not sent")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := conn.sentMsgs()[0].Param(0); got != "@#go" {
		t.Fatalf("wire target = %q, want @#go", got)
	}

	// But it is persisted/broadcast under the bare channel buffer.
	ev := decode[EventData](t, recv(t, a, "event"))
	if ev.Buffer != "#go" {
		t.Fatalf("own STATUSMSG event buffer = %q, want #go", ev.Buffer)
	}
	msgs, err := h.store.Latest(ctx, "libera", "#go", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].Sender != "AlteredParadox" {
		t.Fatalf("persisted under #go: %+v", msgs)
	}
	// No phantom "@#go" buffer was created.
	if phantom, _ := h.store.Latest(ctx, "libera", "@#go", 10); len(phantom) != 0 {
		t.Fatalf("phantom @#go buffer holds %d messages", len(phantom))
	}
}

func waitForNetwork(t *testing.T, h *Hub, name string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for h.network(name) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("network %q never registered", name)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestSessionGetBuffers(t *testing.T) {
	h := newTestHub(t)
	seedHub(t, h, 3)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	conn := &fakeConn{ch: make(chan irc.Event, 4), name: "libera", nick: "AlteredParadox"}
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")

	// Subscribe BEFORE emitting the event: a broadcast is not a
	// synchronization primitive — if Run processed the event before
	// NewSession, the session would legitimately miss it.
	s := h.NewSession()
	defer s.Close()
	conn.ch <- irc.Event{Network: "libera", Kind: irc.EventState, State: irc.StateRegistered}
	recv(t, s, "state") // wait until the state event has been processed

	s.Handle(ctx, request(t, "get_buffers", 3, nil))
	env := recv(t, s, "buffers")
	if env.Seq != 3 {
		t.Fatalf("seq = %d", env.Seq)
	}
	data := decode[BuffersData](t, env)
	if len(data.Networks) != 1 || data.Networks[0].Name != "libera" ||
		data.Networks[0].State != "registered" || data.Networks[0].Nick != "AlteredParadox" {
		t.Fatalf("networks = %+v", data.Networks)
	}
	if len(data.Buffers) != 1 || data.Buffers[0].Buffer != "#go" ||
		data.Buffers[0].Unread != 3 || data.Buffers[0].LastTime != 3000 {
		t.Fatalf("buffers = %+v", data.Buffers)
	}
}

func TestSessionGetBuffersIsBoundedAndExplicitlyTruncated(t *testing.T) {
	h := newTestHub(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn := &fakeConn{ch: make(chan irc.Event), name: "libera", nick: "me"}
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	for i := 0; i < maxBufferResponseRows+1; i++ {
		target := fmt.Sprintf("#%04d-%s", i, strings.Repeat("x", 500))
		if _, err := h.store.Append(ctx, "libera", target, store.Message{
			Time: time.UnixMilli(int64(i + 1)), Sender: "alice", Command: "PRIVMSG", Raw: "message",
		}); err != nil {
			t.Fatal(err)
		}
	}
	s := h.NewSession()
	defer s.Close()
	s.Handle(ctx, request(t, "get_buffers", 1, nil))
	env := recv(t, s, "buffers")
	if len(env.Data) > maxHistoryPayloadBytes {
		t.Fatalf("buffers payload = %d, cap %d", len(env.Data), maxHistoryPayloadBytes)
	}
	got := decode[BuffersData](t, env)
	if !got.Truncated || len(got.Buffers) == 0 || len(got.Buffers) > maxBufferResponseRows {
		t.Fatalf("bounded buffers = %d, truncated=%v", len(got.Buffers), got.Truncated)
	}
	select {
	case <-s.Done():
		t.Fatal("valid bounded buffer response evicted the session")
	default:
	}
}

func TestSessionSendWithEchoMessage(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{
		ch: make(chan irc.Event, 4), name: "libera", nick: "AlteredParadox",
		caps: map[string]bool{"echo-message": true},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")

	s := h.NewSession()
	defer s.Close()

	// With echo-message the send is acked but NOT persisted or broadcast
	// locally — the server's echo is the source of truth.
	s.Handle(ctx, request(t, "send", 8, SendData{Network: "libera", Target: "#go", Text: "hello"}))
	recv(t, s, "ok")
	if msgs, _ := h.store.Latest(ctx, "libera", "#go", 10); len(msgs) != 0 {
		t.Fatalf("self-persisted despite echo-message: %v", msgs)
	}

	// The echo arrives as a normal event and persists once.
	conn.ch <- irc.Event{
		Network: "libera", Kind: irc.EventMessage,
		Msg: ircv4.MustParseMessage(":AlteredParadox!u@h PRIVMSG #go :hello"), Time: time.Now(),
	}
	ev := decode[EventData](t, recv(t, s, "event"))
	if ev.Sender != "AlteredParadox" || ev.Buffer != "#go" {
		t.Fatalf("echo event = %+v", ev)
	}
	msgs, _ := h.store.Latest(ctx, "libera", "#go", 10)
	if len(msgs) != 1 {
		t.Fatalf("persisted %d messages, want 1", len(msgs))
	}
}

func TestRedactionInbound(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event, 8), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)

	s := h.NewSession()
	defer s.Close()

	ev := func(line string) irc.Event {
		return irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
	}

	// A message arrives and is stored...
	conn.ch <- ev("@msgid=bad1 :alice!u@h PRIVMSG #go :something regrettable")
	got := decode[EventData](t, recv(t, s, "event"))
	if got.MsgID != "bad1" {
		t.Fatalf("event = %+v", got)
	}

	// ...then an op redacts it: a redact push fires and the store row is
	// tombstoned.
	conn.ch <- ev(":op!o@h REDACT #go bad1 :off-topic")
	rd := decode[RedactData](t, recv(t, s, "redact"))
	if rd.Buffer != "#go" || rd.MsgID != "bad1" || rd.By != "op" || rd.Reason != "off-topic" {
		t.Fatalf("redact push = %+v", rd)
	}
	msgs, _ := h.store.Latest(ctx, "libera", "#go", 10)
	if len(msgs) != 1 || !msgs[0].Redacted || msgs[0].RedactReason != "off-topic" {
		t.Fatalf("store not tombstoned: %+v", msgs)
	}

	// Redacting an unknown msgid announces nothing.
	conn.ch <- ev(":op!o@h REDACT #go ghost :x")
	// Follow with a normal message; if a stray redact were queued we'd see
	// it first.
	conn.ch <- ev("@msgid=ok1 :alice!u@h PRIVMSG #go :fine message")
	if got := recv(t, s, "event"); got.Type != "event" {
		t.Fatalf("unknown-msgid redact leaked: %+v", got)
	}
}

func TestRedactionOutbound(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{
		ch: make(chan irc.Event), name: "libera", nick: "AlteredParadox",
		caps: map[string]bool{"draft/message-redaction": true},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")

	s := h.NewSession()
	defer s.Close()

	s.Handle(ctx, request(t, "redact", 3, RedactReq{Network: "libera", Buffer: "#go", MsgID: "m1", Reason: "my mistake"}))
	recv(t, s, "ok")
	deadline := time.Now().Add(5 * time.Second)
	for len(conn.sentMsgs()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("REDACT never sent")
		}
		time.Sleep(2 * time.Millisecond)
	}
	if got := conn.sentMsgs()[0].String(); got != "REDACT #go m1 :my mistake" {
		t.Fatalf("wire = %q", got)
	}

	// Without the cap, a redact request is refused, not sent.
	conn.mu.Lock()
	conn.caps = nil
	conn.mu.Unlock()
	before := len(conn.sentMsgs())
	s.Handle(ctx, request(t, "redact", 4, RedactReq{Network: "libera", Buffer: "#go", MsgID: "m2"}))
	if got := decode[ErrorData](t, recv(t, s, "error")); got.Code != "unsupported" {
		t.Fatalf("error code = %q", got.Code)
	}
	if len(conn.sentMsgs()) != before {
		t.Fatal("REDACT sent despite missing cap")
	}
}

func TestMultilineSend(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{
		ch: make(chan irc.Event), name: "libera", nick: "AlteredParadox",
		caps: map[string]bool{"draft/multiline": true},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")

	s := h.NewSession()
	defer s.Close()

	// Multi-line text with the cap goes out as one multiline batch and,
	// without echo, persists as a single message with embedded newlines.
	s.Handle(ctx, request(t, "send", 1, SendData{Network: "libera", Target: "#go", Text: "line one\nline two\nline three"}))
	recv(t, s, "ok", "event")
	if got := conn.multilineSends(); len(got) != 1 || got[0] != "#go|line one\\nline two\\nline three" {
		t.Fatalf("multiline sends = %v", got)
	}
	msgs, _ := h.store.Latest(ctx, "libera", "#go", 10)
	if len(msgs) != 1 || msgs[0].Text != "line one\nline two\nline three" {
		t.Fatalf("stored = %+v", msgs)
	}

	// A single-line message uses a plain PRIVMSG, not a batch.
	s.Handle(ctx, request(t, "send", 2, SendData{Network: "libera", Target: "#go", Text: "just one line"}))
	recv(t, s, "ok", "event")
	if len(conn.multilineSends()) != 1 {
		t.Fatal("single line used a multiline batch")
	}
	if sent := conn.sentMsgs(); len(sent) == 0 || sent[len(sent)-1].Trailing() != "just one line" {
		t.Fatalf("single-line PRIVMSG missing: %v", sent)
	}
}

func TestMultilineSendFallbackWithoutCap(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event), name: "libera", nick: "AlteredParadox"} // no cap
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")

	s := h.NewSession()
	defer s.Close()

	// Without the cap, newlines fall back to one PRIVMSG per line.
	s.Handle(ctx, request(t, "send", 1, SendData{Network: "libera", Target: "#go", Text: "a\nb"}))
	recv(t, s, "ok", "event")
	if len(conn.multilineSends()) != 0 {
		t.Fatal("used multiline batch without the cap")
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(conn.sentMsgs()) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("sent %d PRIVMSGs, want 2", len(conn.sentMsgs()))
		}
		time.Sleep(2 * time.Millisecond)
	}
	sent := conn.sentMsgs()
	if sent[0].Trailing() != "a" || sent[1].Trailing() != "b" {
		t.Fatalf("fallback lines = %q, %q", sent[0].Trailing(), sent[1].Trailing())
	}
}

func TestFallbackLinesRewrapsMultilineAction(t *testing.T) {
	cases := []struct {
		text string
		want []string
	}{
		{"a\nb", []string{"a", "b"}},
		{"\x01ACTION waves\x01", []string{"\x01ACTION waves\x01"}},
		// A multi-line /me: each line becomes its own complete ACTION —
		// the naive split sent "b\x01" as a plain message.
		{"\x01ACTION a\nb\x01", []string{"\x01ACTION a\x01", "\x01ACTION b\x01"}},
		{"\x01ACTION a\r\n\r\nb\n\x01", []string{"\x01ACTION a\x01", "\x01ACTION b\x01"}},
		// Other CTCP and an unterminated ACTION are left to the plain split.
		{"\x01VERSION\x01", []string{"\x01VERSION\x01"}},
		{"\x01ACTION a\nb", []string{"\x01ACTION a", "b"}},
	}
	for _, c := range cases {
		if got := fallbackLines(c.text); !reflect.DeepEqual(got, c.want) {
			t.Errorf("fallbackLines(%q) = %q, want %q", c.text, got, c.want)
		}
	}
}

func TestMonitorFlow(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event, 8), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")

	s := h.NewSession()
	defer s.Close()

	ev := func(line string) irc.Event {
		return irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
	}

	monSet := func() map[string]bool {
		m := map[string]bool{}
		for _, n := range conn.monitoredNicks() {
			m[n] = true
		}
		return m
	}

	// Add two buddies: persisted, and reconciled onto the connection. The
	// reconcile runs synchronously before the "ok", so the desired list the
	// connection last saw is up to date once recv returns.
	s.Handle(ctx, request(t, "monitor_add", 1, MonitorReq{Network: "libera", Nick: "alice"}))
	recv(t, s, "ok", "monitors_changed")
	s.Handle(ctx, request(t, "monitor_add", 2, MonitorReq{Network: "libera", Nick: "bob"}))
	recv(t, s, "ok", "monitors_changed")
	if m := monSet(); !m["alice"] || !m["bob"] || len(m) != 2 {
		t.Fatalf("reconciled list = %v, want alice+bob", conn.monitoredNicks())
	}

	// The server reports alice online, bob offline (730/731); both push.
	conn.ch <- ev(":srv 730 AlteredParadox :alice!u@h")
	if p := decode[PresenceData](t, recv(t, s, "presence")); p.Nick != "alice" || !p.Online {
		t.Fatalf("presence = %+v", p)
	}
	conn.ch <- ev(":srv 731 AlteredParadox :bob")
	if p := decode[PresenceData](t, recv(t, s, "presence")); p.Nick != "bob" || p.Online {
		t.Fatalf("presence = %+v", p)
	}

	// get_monitors reflects the persisted list with current presence.
	s.Handle(ctx, request(t, "get_monitors", 3, map[string]string{"network": "libera"}))
	data := decode[MonitorsData](t, recv(t, s, "monitors"))
	want := map[string]bool{"alice": true, "bob": false}
	if len(data.Monitors) != 2 {
		t.Fatalf("monitors = %+v", data.Monitors)
	}
	for _, m := range data.Monitors {
		if want[m.Nick] != m.Online {
			t.Fatalf("%s online = %v, want %v", m.Nick, m.Online, want[m.Nick])
		}
	}

	// Removing reconciles the connection to the shrunken list and pushes an
	// offline presence.
	s.Handle(ctx, request(t, "monitor_remove", 4, MonitorReq{Network: "libera", Nick: "alice"}))
	recv(t, s, "ok", "presence", "monitors_changed")
	if got := conn.monitoredNicks(); len(got) != 1 || got[0] != "bob" {
		t.Fatalf("reconciled after remove = %v, want [bob]", got)
	}
	if list, _ := h.store.Monitors(ctx, "libera"); len(list) != 1 || list[0] != "bob" {
		t.Fatalf("stored monitors after remove = %v", list)
	}

	// A bad nick is rejected without touching the store.
	s.Handle(ctx, request(t, "monitor_add", 5, MonitorReq{Network: "libera", Nick: "bad nick"}))
	if got := decode[ErrorData](t, recv(t, s, "error")); got.Code != "bad_request" {
		t.Fatalf("bad nick code = %q", got.Code)
	}

	// Removal clears cached presence: re-adding alice must not resurface her
	// pre-removal "online" state before a fresh 730/731 arrives.
	s.Handle(ctx, request(t, "monitor_add", 8, MonitorReq{Network: "libera", Nick: "alice"}))
	recv(t, s, "ok", "monitors_changed")
	s.Handle(ctx, request(t, "get_monitors", 9, map[string]string{"network": "libera"}))
	for _, m := range decode[MonitorsData](t, recv(t, s, "monitors")).Monitors {
		if m.Nick == "alice" && m.Online {
			t.Fatal("re-added alice shows stale pre-removal presence")
		}
	}
	s.Handle(ctx, request(t, "monitor_remove", 10, MonitorReq{Network: "libera", Nick: "alice"}))
	recv(t, s, "ok", "presence", "monitors_changed")

	// A casemapping-equivalent duplicate is rejected: the server folds BOB to
	// the existing bob, so a second row would render two entries sharing one
	// server-side monitor (one stuck offline; removing either breaks both).
	s.Handle(ctx, request(t, "monitor_add", 7, MonitorReq{Network: "libera", Nick: "BOB"}))
	if got := decode[ErrorData](t, recv(t, s, "error")); got.Code != "bad_request" {
		t.Fatalf("casemapped dup code = %q", got.Code)
	}
	if list, _ := h.store.Monitors(ctx, "libera"); len(list) != 1 {
		t.Fatalf("casemapped dup persisted: %v", list)
	}

	// Removal by a casemapped spelling resolves the STORED row: removing
	// "BOB" must delete the "bob" row (byte-exact delete would miss it while
	// the wire MONITOR - still stopped upstream monitoring).
	s.Handle(ctx, request(t, "monitor_remove", 11, MonitorReq{Network: "libera", Nick: "BOB"}))
	recv(t, s, "ok", "presence", "monitors_changed")
	if list, _ := h.store.Monitors(ctx, "libera"); len(list) != 0 {
		t.Fatalf("casemapped remove left rows: %v", list)
	}
	s.Handle(ctx, request(t, "monitor_add", 12, MonitorReq{Network: "libera", Nick: "bob"}))
	recv(t, s, "ok", "monitors_changed") // restore for the assertions below

	// An EXACT-duplicate add is an idempotent no-op — "ok", not an error, and no
	// second row (even at capacity the existence check precedes the cap).
	s.Handle(ctx, request(t, "monitor_add", 13, MonitorReq{Network: "libera", Nick: "bob"}))
	recv(t, s, "ok")
	if list, _ := h.store.Monitors(ctx, "libera"); len(list) != 1 {
		t.Fatalf("exact-duplicate add changed the list: %v", list)
	}

	// An INVALID legacy row (persisted by an older, laxer version) must still
	// be removable — validation only gates adds. The removal deletes the row;
	// the reconcile that follows never puts the invalid nick on the wire (the
	// manager's ReconcileMonitored filters invalid targets — unit-tested in the
	// irc package).
	if err := h.store.AddMonitor(ctx, "libera", "bad nick"); err != nil {
		t.Fatal(err)
	}
	s.Handle(ctx, request(t, "monitor_remove", 6, MonitorReq{Network: "libera", Nick: "bad nick"}))
	recv(t, s, "ok", "presence", "monitors_changed")
	if list, _ := h.store.Monitors(ctx, "libera"); len(list) != 1 || list[0] != "bob" {
		t.Fatalf("stored monitors after legacy remove = %v", list)
	}
}

func TestMonitorReestablishedOnRegistration(t *testing.T) {
	h := newTestHub(t)
	if err := h.store.AddMonitor(context.Background(), "libera", "alice"); err != nil {
		t.Fatal(err)
	}
	conn := &fakeConn{ch: make(chan irc.Event, 4), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)

	// Registration alone must NOT re-establish MONITOR: the ISUPPORT burst
	// (which carries the MONITOR limit) is only known once the welcome burst
	// ends (376/422).
	conn.ch <- irc.Event{Network: "libera", Kind: irc.EventState, State: irc.StateRegistered}
	conn.ch <- irc.Event{
		Network: "libera", Kind: irc.EventMessage,
		Msg: ircv4.MustParseMessage(":srv 376 AlteredParadox :End of /MOTD"), Time: time.Now(),
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got := conn.monitoredNicks(); len(got) == 1 && got[0] == "alice" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("ReconcileMonitored not called with the persisted list; got %v", conn.monitoredNicks())
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// A 734 (list full) passes the rejection and complete persisted snapshot to the
// connection, which can authoritatively clear+rebuild without racing a monitor
// mutation.
func TestMonitor734ReReconciles(t *testing.T) {
	h := newTestHub(t)
	for _, n := range []string{"alice", "bob"} {
		if err := h.store.AddMonitor(context.Background(), "libera", n); err != nil {
			t.Fatal(err)
		}
	}
	conn := &fakeConn{ch: make(chan irc.Event, 8), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)

	conn.ch <- irc.Event{Network: "libera", Kind: irc.EventState, State: irc.StateRegistered}
	conn.ch <- irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(":srv 376 AlteredParadox :End"), Time: time.Now()}
	// Wait for the registration reconcile.
	waitFor(t, func() bool { return len(conn.monitoredNicks()) == 2 })

	// The server rejects "bob" with a limit of 5.
	conn.ch <- irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(":srv 734 AlteredParadox 5 bob :Monitor list is full"), Time: time.Now()}
	waitFor(t, func() bool {
		r := conn.rejectedNicks()
		return len(r) == 1 && r[0] == "bob"
	})
	// The recovery received the full desired list; the real manager clears and
	// rebuilds this snapshot at the newly learned cap.
	if got := conn.monitoredNicks(); len(got) != 2 {
		t.Fatalf("post-734 reconcile list = %v, want the full desired list", got)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met within 5s")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestSessionCommand(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")

	s := h.NewSession()
	defer s.Close()

	cases := []struct {
		name    string
		data    CommandData
		wantErr string // "" = ok expected
		sent    string // expected wire form when ok
	}{
		{
			name: "join",
			data: CommandData{Network: "libera", Command: "join", Params: []string{"#go"}},
			sent: "JOIN #go",
		},
		{
			name: "join with key",
			data: CommandData{Network: "libera", Command: "JOIN", Params: []string{"#priv", "sekrit"}},
			sent: "JOIN #priv sekrit",
		},
		{
			name: "part with reason",
			data: CommandData{Network: "libera", Command: "PART", Params: []string{"#go", "later folks"}},
			sent: "PART #go :later folks",
		},
		{
			name: "topic",
			data: CommandData{Network: "libera", Command: "TOPIC", Params: []string{"#go", "new topic here"}},
			sent: "TOPIC #go :new topic here",
		},
		{
			name: "nick",
			data: CommandData{Network: "libera", Command: "NICK", Params: []string{"AlteredParadox2"}},
			sent: "NICK AlteredParadox2",
		},
		{
			name:    "disallowed command",
			data:    CommandData{Network: "libera", Command: "OPER", Params: []string{"x", "y"}},
			wantErr: "bad_request",
		},
		{
			name:    "too many params",
			data:    CommandData{Network: "libera", Command: "NICK", Params: []string{"a", "b"}},
			wantErr: "bad_request",
		},
		{
			name:    "missing params",
			data:    CommandData{Network: "libera", Command: "JOIN"},
			wantErr: "bad_request",
		},
		{
			name:    "crlf injection rejected",
			data:    CommandData{Network: "libera", Command: "JOIN", Params: []string{"#go\r\nQUIT"}},
			wantErr: "bad_request",
		},
		{
			name:    "space in non-final param rejected",
			data:    CommandData{Network: "libera", Command: "JOIN", Params: []string{"#a #b", "key"}},
			wantErr: "bad_request",
		},
		{
			name:    "unknown network",
			data:    CommandData{Network: "ghost", Command: "JOIN", Params: []string{"#go"}},
			wantErr: "unknown_network",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := len(conn.sentMsgs())
			s.Handle(ctx, request(t, "command", 4, tc.data))
			if tc.wantErr != "" {
				if got := decode[ErrorData](t, recv(t, s, "error")); got.Code != tc.wantErr {
					t.Fatalf("error code = %q, want %q", got.Code, tc.wantErr)
				}
				if len(conn.sentMsgs()) != before {
					t.Fatal("rejected command still hit the wire")
				}
				return
			}
			recv(t, s, "ok")
			sent := conn.sentMsgs()
			if got := sent[len(sent)-1].String(); got != tc.sent {
				t.Fatalf("wire = %q, want %q", got, tc.sent)
			}
		})
	}
}

func TestSessionGetChannel(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{
		ch: make(chan irc.Event), name: "libera", nick: "AlteredParadox",
		topic: "welcome",
		chans: map[string][]irc.Member{
			"#go": {{Nick: "alice", Prefix: "@+"}, {Nick: "AlteredParadox"}, {Nick: "bob", Prefix: "+", Away: true}},
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")

	s := h.NewSession()
	defer s.Close()

	s.Handle(ctx, request(t, "get_channel", 5, ChannelReq{Network: "libera", Buffer: "#go"}))
	got := decode[ChannelData](t, recv(t, s, "channel"))
	if !got.Joined || got.Topic != "welcome" || len(got.Members) != 3 {
		t.Fatalf("channel = %+v", got)
	}
	// get_channel lazily requests membership (no-implicit-names path).
	if names := conn.namesReqs(); len(names) == 0 || names[len(names)-1] != "#go" {
		t.Fatalf("EnsureNames not called: %v", names)
	}
	if got.Members[0].Nick != "alice" || got.Members[0].Prefix != "@+" {
		t.Fatalf("members = %+v", got.Members)
	}
	if !got.Members[2].Away {
		t.Fatalf("away flag lost: %+v", got.Members[2])
	}

	// Unjoined buffer (a PM) answers joined=false, not an error.
	s.Handle(ctx, request(t, "get_channel", 6, ChannelReq{Network: "libera", Buffer: "alice"}))
	if got := decode[ChannelData](t, recv(t, s, "channel")); got.Joined || len(got.Members) != 0 {
		t.Fatalf("pm channel = %+v", got)
	}
	// Unknown network likewise.
	s.Handle(ctx, request(t, "get_channel", 7, ChannelReq{Network: "ghost", Buffer: "#go"}))
	if got := decode[ChannelData](t, recv(t, s, "channel")); got.Joined {
		t.Fatalf("ghost network = %+v", got)
	}
}

func TestSessionGetChannelIsBoundedAndExplicitlyTruncated(t *testing.T) {
	h := newTestHub(t)
	members := make([]irc.Member, maxChannelResponseMembers+20)
	large := strings.Repeat("\x01", 512)
	for i := range members {
		members[i] = irc.Member{
			Nick: fmt.Sprintf("nick%04d", i), Account: large, User: large, Host: large,
		}
	}
	conn := &fakeConn{
		ch: make(chan irc.Event), name: "libera", nick: "me",
		chans: map[string][]irc.Member{"#large": members},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	defer s.Close()
	s.Handle(ctx, request(t, "get_channel", 1, ChannelReq{Network: "libera", Buffer: "#large"}))
	env := recv(t, s, "channel")
	if len(env.Data) > maxHistoryPayloadBytes {
		t.Fatalf("channel payload = %d, cap %d", len(env.Data), maxHistoryPayloadBytes)
	}
	got := decode[ChannelData](t, env)
	if !got.Joined || !got.Truncated || len(got.Members) == 0 || len(got.Members) >= maxChannelResponseMembers {
		t.Fatalf("bounded channel = joined=%v members=%d truncated=%v", got.Joined, len(got.Members), got.Truncated)
	}
	// A byte-capped page yields a correspondingly earlier cursor: the folded
	// key of the last member that fit, so the next page resumes there.
	last := got.Members[len(got.Members)-1].Nick
	if got.MembersAfter != conn.Fold(last) {
		t.Fatalf("members_after = %q, want fold(%q)", got.MembersAfter, last)
	}
	s.Handle(ctx, request(t, "get_channel", 2, ChannelReq{Network: "libera", Buffer: "#large", After: got.MembersAfter}))
	next := decode[ChannelData](t, recv(t, s, "channel"))
	if len(next.Members) == 0 || conn.Fold(next.Members[0].Nick) <= got.MembersAfter {
		t.Fatalf("cursor page did not advance: first=%v after=%q", next.Members, got.MembersAfter)
	}
	select {
	case <-s.Done():
		t.Fatal("valid bounded channel response evicted the session")
	default:
	}
}

// TestSessionGetChannelCursorPagesThroughFullRoster walks a channel larger
// than the per-response member cap with the `after` cursor and checks the
// union of pages is the complete roster, each member exactly once.
func TestSessionGetChannelCursorPagesThroughFullRoster(t *testing.T) {
	h := newTestHub(t)
	members := make([]irc.Member, maxChannelResponseMembers*2+88)
	for i := range members {
		members[i] = irc.Member{Nick: fmt.Sprintf("nick%04d", i)}
	}
	conn := &fakeConn{
		ch: make(chan irc.Event), name: "libera", nick: "me",
		chans: map[string][]irc.Member{"#big": members},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	defer s.Close()

	seen := map[string]bool{}
	after := ""
	for page, seq := 0, 1; ; page, seq = page+1, seq+1 {
		if page > 10 {
			t.Fatal("cursor walk did not terminate")
		}
		s.Handle(ctx, request(t, "get_channel", int64(seq), ChannelReq{Network: "libera", Buffer: "#big", After: after}))
		got := decode[ChannelData](t, recv(t, s, "channel"))
		if !got.Joined {
			t.Fatalf("page %d: joined=false", page)
		}
		if len(got.Members) > maxChannelResponseMembers {
			t.Fatalf("page %d: %d members exceeds the per-page cap", page, len(got.Members))
		}
		for _, m := range got.Members {
			if seen[m.Nick] {
				t.Fatalf("page %d: duplicate member %q across pages", page, m.Nick)
			}
			seen[m.Nick] = true
		}
		if !got.Truncated {
			if got.MembersAfter != "" {
				t.Fatalf("final page still carries a cursor %q", got.MembersAfter)
			}
			break
		}
		if got.MembersAfter == "" || got.MembersAfter <= after {
			t.Fatalf("page %d: cursor %q did not advance past %q", page, got.MembersAfter, after)
		}
		after = got.MembersAfter
	}
	if len(seen) != len(members) {
		t.Fatalf("walked %d members, want %d", len(seen), len(members))
	}
}

func TestHubBroadcastsMembersChanged(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event, 8), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)

	s := h.NewSession()
	defer s.Close()

	ev := func(line string) irc.Event {
		return irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
	}

	// JOIN: hint names the channel (and the JOIN also persists as event).
	conn.ch <- ev(":alice!u@h JOIN #go")
	if got := decode[MembersChangedData](t, recv(t, s, "members_changed")); got.Buffer != "#go" {
		t.Fatalf("hint = %+v", got)
	}
	recv(t, s, "event")

	// QUIT is not persisted but still hints, network-wide.
	conn.ch <- ev(":alice!u@h QUIT :bye")
	if got := decode[MembersChangedData](t, recv(t, s, "members_changed")); got.Buffer != "" {
		t.Fatalf("quit hint = %+v", got)
	}

	// End of NAMES hints its channel.
	conn.ch <- ev(":srv 366 AlteredParadox #go :End of /NAMES list")
	if got := decode[MembersChangedData](t, recv(t, s, "members_changed")); got.Buffer != "#go" {
		t.Fatalf("366 hint = %+v", got)
	}

	// End of WHO (WHOX away/account discovery) hints its channel too,
	// and the 354 data lines themselves stay silent.
	conn.ch <- ev(":srv 354 AlteredParadox 152 alice G aliceacct")
	conn.ch <- ev(":srv 315 AlteredParadox #go :End of WHO list")
	if got := decode[MembersChangedData](t, recv(t, s, "members_changed")); got.Buffer != "#go" {
		t.Fatalf("315 hint = %+v", got)
	}
	expectSilence(t, s)

	// account-notify hints network-wide.
	conn.ch <- ev(":alice!u@h ACCOUNT aliceacct")
	if got := decode[MembersChangedData](t, recv(t, s, "members_changed")); got.Buffer != "" {
		t.Fatalf("ACCOUNT hint = %+v", got)
	}

	// Ordinary PRIVMSG does not hint.
	conn.ch <- ev(":alice!u@h PRIVMSG #go :hi")
	if env := recv(t, s, "event"); env.Type != "event" {
		t.Fatalf("got %+v", env)
	}
}

func TestTypingOutbound(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{
		ch: make(chan irc.Event), name: "libera", nick: "AlteredParadox",
		caps: map[string]bool{"message-tags": true},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")

	s := h.NewSession()
	defer s.Close()

	// Fire-and-forget (no seq): TAGMSG goes out, nothing comes back.
	s.Handle(ctx, request(t, "typing", 0, TypingData{Network: "libera", Buffer: "#go", State: "active"}))
	deadline := time.Now().Add(5 * time.Second)
	for len(conn.sentMsgs()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("TAGMSG never sent")
		}
		time.Sleep(2 * time.Millisecond)
	}
	if got := conn.sentMsgs()[0].String(); got != "@+typing=active TAGMSG #go" {
		t.Fatalf("wire = %q", got)
	}
	expectSilence(t, s)

	// With a seq, it is acked.
	s.Handle(ctx, request(t, "typing", 9, TypingData{Network: "libera", Buffer: "#go", State: "done"}))
	recv(t, s, "ok")

	// Invalid state: dropped, not relayed.
	before := len(conn.sentMsgs())
	s.Handle(ctx, request(t, "typing", 0, TypingData{Network: "libera", Buffer: "#go", State: "typing!"}))
	expectSilence(t, s)
	if len(conn.sentMsgs()) != before {
		t.Fatal("invalid state hit the wire")
	}

	// Without message-tags the notification is silently suppressed.
	conn.mu.Lock()
	conn.caps = nil
	conn.mu.Unlock()
	s.Handle(ctx, request(t, "typing", 10, TypingData{Network: "libera", Buffer: "#go", State: "active"}))
	recv(t, s, "ok")
	if len(conn.sentMsgs()) != before {
		t.Fatal("TAGMSG sent without message-tags")
	}
}

func TestTypingInbound(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event, 8), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)

	s := h.NewSession()
	defer s.Close()

	ev := func(line string) irc.Event {
		return irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
	}

	// Channel typing is pushed with the channel buffer.
	conn.ch <- ev("@+typing=active :alice!u@h TAGMSG #go")
	got := decode[TypingData](t, recv(t, s, "typing"))
	if got.Buffer != "#go" || got.Nick != "alice" || got.State != "active" {
		t.Fatalf("typing = %+v", got)
	}

	// PM typing files under the sender's query buffer.
	conn.ch <- ev("@+typing=paused :bob!u@h TAGMSG AlteredParadox")
	got = decode[TypingData](t, recv(t, s, "typing"))
	if got.Buffer != "bob" || got.State != "paused" {
		t.Fatalf("pm typing = %+v", got)
	}

	// Our own echo, foreign-target TAGMSG, and tagless TAGMSG: silence.
	conn.ch <- ev("@+typing=active :AlteredParadox!u@h TAGMSG #go")
	conn.ch <- ev("@+typing=active :carol!u@h TAGMSG dave")
	conn.ch <- ev("@example/other=1 :alice!u@h TAGMSG #go")
	expectSilence(t, s)

	// TAGMSG is never persisted.
	if msgs, _ := h.store.Latest(ctx, "libera", "#go", 10); len(msgs) != 0 {
		t.Fatalf("TAGMSG persisted: %v", msgs)
	}
}

func TestChatHistoryBackfillFlow(t *testing.T) {
	h := newTestHub(t)
	// Existing history: the resume point for backfill.
	if _, err := h.store.Append(context.Background(), "libera", "#go", store.Message{
		Time: time.UnixMilli(5000), MsgID: "seed", Sender: "alice", Command: "PRIVMSG", Raw: "seed msg",
	}); err != nil {
		t.Fatal(err)
	}

	// A query buffer backfills at registration; the channel on JOIN.
	if _, err := h.store.Append(context.Background(), "libera", "bob", store.Message{
		Time: time.UnixMilli(4000), MsgID: "pm", Sender: "bob", Command: "PRIVMSG", Raw: "pm msg",
	}); err != nil {
		t.Fatal(err)
	}

	conn := &fakeConn{ch: make(chan irc.Event, 16), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)

	s := h.NewSession()
	defer s.Close()

	// Registration + end of the welcome burst backfills the query buffer
	// only. StateRegistered alone must not: the CHATHISTORY/MSGREFTYPES
	// ISUPPORT tokens are only known once 376/422 lands.
	conn.ch <- irc.Event{Network: "libera", Kind: irc.EventState, State: irc.StateRegistered}
	recv(t, s, "state")
	if got := conn.histReqs(); len(got) != 0 {
		t.Fatalf("backfill before the welcome burst ended: %v", got)
	}
	conn.ch <- irc.Event{
		Network: "libera", Kind: irc.EventMessage,
		Msg: ircv4.MustParseMessage(":srv 376 AlteredParadox :End of /MOTD"), Time: time.Now(),
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(conn.histReqs()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("query backfill never requested")
		}
		time.Sleep(2 * time.Millisecond)
	}
	if got := conn.histReqs(); len(got) != 1 || got[0] != "bob@4000@pm" {
		t.Fatalf("registration backfill = %v", got)
	}

	// Our JOIN echo triggers the channel backfill.
	conn.ch <- irc.Event{
		Network: "libera", Kind: irc.EventMessage,
		Msg: ircv4.MustParseMessage(":AlteredParadox!u@h JOIN #go"), Time: time.Now(),
	}
	for len(conn.histReqs()) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("channel backfill never requested")
		}
		time.Sleep(2 * time.Millisecond)
	}
	if got := conn.histReqs()[1]; got != "#go@5000@seed" {
		t.Fatalf("channel backfill request = %q", got)
	}
	recv(t, s, "members_changed", "event") // JOIN side effects

	// The replay batch: persisted, but no live event/members pushes; a
	// history_changed hint follows the batch close.
	ev := func(line string) irc.Event {
		return irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
	}
	conn.ch <- ev(":srv BATCH +r1 chathistory #go")
	conn.ch <- ev("@batch=r1;msgid=h1;time=2026-07-15T00:00:06.000Z :bob!u@h PRIVMSG #go :missed one")
	conn.ch <- ev("@batch=r1;msgid=h2;time=2026-07-15T00:00:07.000Z :bob!u@h JOIN #go")
	conn.ch <- ev(":srv BATCH -r1")
	hint := decode[HistoryChangedData](t, recv(t, s, "history_changed", "event", "members_changed"))
	if hint.Network != "libera" || hint.Buffer != "#go" {
		t.Fatalf("hint = %+v", hint)
	}

	msgs, err := h.store.Latest(ctx, "libera", "#go", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 4 || msgs[1].Raw == "" || msgs[1].MsgID != "h1" {
		t.Fatalf("persisted: %+v", msgs)
	}
	if !msgs[1].Time.Equal(time.Date(2026, 7, 15, 0, 0, 6, 0, time.UTC)) {
		t.Fatalf("server-time not applied: %v", msgs[1].Time)
	}

	// Re-delivery of an already-stored msgid (overlapping backfill) is
	// dropped silently, even outside a batch.
	conn.ch <- ev("@msgid=h1;time=2026-07-15T00:00:06.000Z :bob!u@h PRIVMSG #go :missed one")
	expectSilence(t, s)
	if msgs, _ := h.store.Latest(ctx, "libera", "#go", 10); len(msgs) != 4 {
		t.Fatalf("duplicate persisted: %d rows", len(msgs))
	}

	// Live traffic still pushes normally.
	conn.ch <- ev("@msgid=live1 :bob!u@h PRIVMSG #go :fresh")
	if got := decode[EventData](t, recv(t, s, "event")); got.Raw == "" || got.MsgID != "live1" {
		t.Fatalf("live event = %+v", got)
	}

	// Beyond the query and the joined channel there is exactly one more
	// request: the follow-up of #go's page, which was short but neither
	// empty nor end-tagged, anchored at its last message.
	wantNext := fmt.Sprintf("#go@%d@h2", time.Date(2026, 7, 15, 0, 0, 7, 0, time.UTC).UnixMilli())
	if got := conn.histReqs(); len(got) != 3 || got[2] != wantNext {
		t.Fatalf("backfill requests = %v, want a third %q", got, wantNext)
	}
}

// Our own CTCP ACTION ("/me"), persisted as a no-msgid placeholder on a
// no-echo server, must be reconciled — not duplicated — when chathistory
// later replays it. The placeholder's stored Text is normalized the same
// way the replay path normalizes (searchText unwraps \x01ACTION…\x01), so
// AdoptOwnMsgID can match it and stamp the server's msgid onto it.
func TestOwnActionReplayDedup(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event, 16), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")

	s := h.NewSession()
	defer s.Close()

	// We sent "/me waves" — persistOwn stores the local placeholder.
	s.persistOwn(ctx, conn, "libera", "#go", "\x01ACTION waves\x01", nil)
	recv(t, s, "event")

	ev := func(line string) irc.Event {
		return irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
	}
	conn.ch <- ev(":srv BATCH +r1 chathistory #go")
	conn.ch <- ev("@batch=r1;msgid=act1;time=2026-07-15T00:00:06.000Z :AlteredParadox!u@h PRIVMSG #go :\x01ACTION waves\x01")
	conn.ch <- ev(":srv BATCH -r1")
	recv(t, s, "history_changed", "event", "members_changed")

	msgs, err := h.store.Latest(ctx, "libera", "#go", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 {
		t.Fatalf("own action duplicated after replay: %d rows: %+v", len(msgs), msgs)
	}
	if msgs[0].MsgID != "act1" {
		t.Fatalf("placeholder did not adopt the server msgid: %+v", msgs[0])
	}
}

// A chathistory replay of a PM query must file under the batch target, not by
// re-deriving from the CURRENT nick: our nick may have changed since (a /nick
// or a reconnect collision-fallback), and the replayed lines carry the OLD
// nick. With current-nick routing both the incoming and the outgoing PM would
// be silently dropped.
func TestReplayPMRoutesByBatchTargetAfterNickChange(t *testing.T) {
	h := newTestHub(t)
	// We are now "AlteredParadox_" but the replayed PM history is from when we were "AlteredParadox".
	conn := &fakeConn{ch: make(chan irc.Event, 16), name: "libera", nick: "AlteredParadox_"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")

	ev := func(line string) irc.Event {
		return irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
	}
	conn.ch <- ev(":srv BATCH +r1 chathistory bob")
	// Incoming, addressed to our OLD nick; outgoing, sent under our OLD nick.
	conn.ch <- ev("@batch=r1;msgid=h1;time=2026-07-15T00:00:06.000Z :bob!u@h PRIVMSG AlteredParadox :hi there")
	conn.ch <- ev("@batch=r1;msgid=h2;time=2026-07-15T00:00:07.000Z :AlteredParadox!u@h PRIVMSG bob :hey bob")
	conn.ch <- ev(":srv BATCH -r1")

	deadline := time.Now().Add(5 * time.Second)
	for {
		msgs, _ := h.store.Latest(ctx, "libera", "bob", 10)
		if len(msgs) >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("PM history not filed under the bob query (got %d)", len(msgs))
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Nothing leaked into a phantom buffer named after either nick.
	for _, phantom := range []string{"AlteredParadox", "AlteredParadox_"} {
		if m, _ := h.store.Latest(ctx, "libera", phantom, 10); len(m) != 0 {
			t.Fatalf("PM history misfiled under phantom buffer %q: %+v", phantom, m)
		}
	}
}

// A hostile server that closes a paginated chathistory batch for an
// endlessly varying target must not grow the per-connection backfillPages
// map without bound.
func TestBackfillTargetsCap(t *testing.T) {
	h := newTestHub(t)
	c := &fakeConn{ch: make(chan irc.Event, 1), name: "libera", nick: "AlteredParadox"}
	batches := map[string]*histBatch{}
	pages := map[string]int{}
	ps := c.HistoryPageSize()
	for i := 0; i < maxBackfillTargets+100; i++ {
		ref := "b" + strconv.Itoa(i)
		// A full-page batch with a resume point qualifies for a follow-up.
		batches[ref] = &histBatch{target: "#c" + strconv.Itoa(i), count: ps, lastTS: 1}
		ev := irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage("BATCH -" + ref)}
		h.trackHistoryBatch(context.Background(), ev, c, batches, pages)
	}
	if len(pages) > maxBackfillTargets {
		t.Fatalf("backfillPages = %d keys, want <= %d", len(pages), maxBackfillTargets)
	}
}

func TestReadMarkerBridgeOutbound(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{
		ch: make(chan irc.Event), name: "libera", nick: "AlteredParadox",
		caps: map[string]bool{"draft/read-marker": true},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")

	s := h.NewSession()
	defer s.Close()

	if _, err := h.store.Append(ctx, "libera", "#go", store.Message{
		Time: time.UnixMilli(1752570000000), Sender: "a", Command: "PRIVMSG", Raw: ":a PRIVMSG #go :hi",
	}); err != nil {
		t.Fatal(err)
	}
	s.Handle(ctx, request(t, "set_read_marker", 2, SetMarkerData{Network: "libera", Buffer: "#go", Time: 1752570000000}))
	recv(t, s, "read_marker")
	deadline := time.Now().Add(5 * time.Second)
	for len(conn.sentMsgs()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("MARKREAD never sent upstream")
		}
		time.Sleep(2 * time.Millisecond)
	}
	if got := conn.sentMsgs()[0].String(); got != "MARKREAD #go timestamp=2025-07-15T09:00:00.000Z" {
		t.Fatalf("wire = %q", got)
	}

	// A regressing set sends the authoritative (newer) value upstream,
	// never the regression.
	s.Handle(ctx, request(t, "set_read_marker", 3, SetMarkerData{Network: "libera", Buffer: "#go", Time: 1000}))
	recv(t, s, "read_marker")
	for len(conn.sentMsgs()) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("second MARKREAD never sent")
		}
		time.Sleep(2 * time.Millisecond)
	}
	if got := conn.sentMsgs()[1].String(); got != "MARKREAD #go timestamp=2025-07-15T09:00:00.000Z" {
		t.Fatalf("regression leaked upstream: %q", got)
	}
}

func TestReadMarkerBridgeInbound(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event, 8), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)

	s := h.NewSession()
	defer s.Close()

	ev := func(line string) irc.Event {
		return irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
	}

	// Markers never create buffers: #go needs stored scrollback first.
	if _, err := h.store.Append(ctx, "libera", "#go", store.Message{
		Time: time.UnixMilli(1752570000000), Sender: "a", Command: "PRIVMSG", Raw: ":a PRIVMSG #go :hi",
	}); err != nil {
		t.Fatal(err)
	}

	// Another device of ours read #go: store updates and sessions learn.
	conn.ch <- ev(":irc.test MARKREAD #go timestamp=2025-07-15T09:00:00.000Z")
	got := decode[MarkerData](t, recv(t, s, "read_marker"))
	if got.Buffer != "#go" || got.Time != 1752570000000 {
		t.Fatalf("marker push = %+v", got)
	}
	stored, err := h.store.ReadMarker(ctx, "libera", "#go")
	if err != nil || stored.UnixMilli() != 1752570000000 {
		t.Fatalf("stored = %v, %v", stored, err)
	}

	// An older upstream value never regresses the marker; the push
	// carries the authoritative newer one.
	conn.ch <- ev(":irc.test MARKREAD #go timestamp=2020-01-01T00:00:00.000Z")
	got = decode[MarkerData](t, recv(t, s, "read_marker"))
	if got.Time != 1752570000000 {
		t.Fatalf("regressed to %d", got.Time)
	}

	// The "*" no-marker reply and garbage are ignored, not persisted.
	conn.ch <- ev(":irc.test MARKREAD alice *")
	conn.ch <- ev(":irc.test MARKREAD alice timestamp=yesterday")
	expectSilence(t, s)
	if m, _ := h.store.ReadMarker(ctx, "libera", "alice"); !m.IsZero() {
		t.Fatalf("garbage set a marker: %v", m)
	}
}

func TestReadMarkerFetchedForQueriesOnRegistration(t *testing.T) {
	h := newTestHub(t)
	if _, err := h.store.Append(context.Background(), "libera", "bob", store.Message{
		Time: time.UnixMilli(4000), Sender: "bob", Command: "PRIVMSG", Raw: "pm",
	}); err != nil {
		t.Fatal(err)
	}
	conn := &fakeConn{
		ch: make(chan irc.Event, 8), name: "libera", nick: "AlteredParadox",
		caps: map[string]bool{"draft/read-marker": true},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)

	conn.ch <- irc.Event{Network: "libera", Kind: irc.EventState, State: irc.StateRegistered}
	conn.ch <- irc.Event{
		Network: "libera", Kind: irc.EventMessage,
		Msg: ircv4.MustParseMessage(":srv 376 AlteredParadox :End of /MOTD"), Time: time.Now(),
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var get bool
		for _, m := range conn.sentMsgs() {
			if m.String() == "MARKREAD bob" {
				get = true
			}
		}
		if get {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("MARKREAD get never sent; sent: %v", conn.sentMsgs())
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestSessionIgnoresUnknownInput(t *testing.T) {
	h := newTestHub(t)
	s := h.NewSession()
	defer s.Close()
	ctx := context.Background()

	// Unknown type: ignored (forward-compat rule).
	s.Handle(ctx, Envelope{V: ProtocolVersion, Type: "frobnicate", Seq: 9})
	expectSilence(t, s)
	// Unknown protocol version: ignored entirely.
	s.Handle(ctx, request(t, "get_history", 9, HistoryReq{Network: "n", Buffer: "#b"}))
	env := recv(t, s, "history") // sanity: v1 works...
	_ = env
	s.Handle(ctx, Envelope{V: 99, Type: "get_history", Seq: 10})
	expectSilence(t, s)
	// Malformed data on a known type: error, session survives.
	s.Handle(ctx, Envelope{V: ProtocolVersion, Type: "send", Seq: 11, Data: json.RawMessage(`"not an object"`)})
	if got := decode[ErrorData](t, recv(t, s, "error")); got.Code != "bad_request" {
		t.Fatalf("error code = %q", got.Code)
	}
}

func TestSlowSessionEvicted(t *testing.T) {
	h := newTestHub(t)
	s := h.NewSession()
	defer s.Close()

	// Never drain: the buffer fills, then the next broadcast evicts.
	for i := 0; i < sessionBuffer+1; i++ {
		h.broadcast(envelope("event", 0, EventData{Raw: "x"}))
	}
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("slow session was not evicted")
	}

	// A healthy session created afterwards still receives broadcasts.
	s2 := h.NewSession()
	defer s2.Close()
	h.broadcast(envelope("event", 0, EventData{Raw: "y"}))
	recv(t, s2, "event")
}

func TestHubBroadcastsStateAndEvents(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event, 4), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)

	s := h.NewSession()
	defer s.Close()

	conn.ch <- irc.Event{Network: "libera", Kind: irc.EventState, State: irc.StateRegistered}
	st := decode[StateData](t, recv(t, s, "state"))
	if st.Network != "libera" || st.State != "registered" {
		t.Fatalf("state = %+v", st)
	}

	conn.ch <- irc.Event{
		Network: "libera", Kind: irc.EventMessage,
		Msg: ircv4.MustParseMessage("@msgid=z1 :alice!u@h PRIVMSG #go :hi"), Time: time.Now(),
	}
	ev := decode[EventData](t, recv(t, s, "event"))
	if ev.Buffer != "#go" || ev.Sender != "alice" || ev.MsgID != "z1" || ev.ID == 0 {
		t.Fatalf("event = %+v", ev)
	}
}

func TestPrefsFlow(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()
	a := h.NewSession()
	defer a.Close()
	b := h.NewSession()
	defer b.Close()

	// Nothing stored yet: prefs is null/absent.
	a.Handle(ctx, request(t, "get_prefs", 1, nil))
	if d := decode[PrefsData](t, recv(t, a, "prefs")); len(d.Prefs) != 0 {
		t.Fatalf("initial prefs = %s", d.Prefs)
	}

	// Setting from session A acks A and pushes the blob to B, not A.
	blob := `{"theme":"dark","accent":"rose"}`
	a.Handle(ctx, request(t, "set_prefs", 2, PrefsData{Prefs: json.RawMessage(blob)}))
	recv(t, a, "ok")
	if d := decode[PrefsData](t, recv(t, b, "prefs")); string(d.Prefs) != blob {
		t.Fatalf("pushed prefs = %s", d.Prefs)
	}

	// get_prefs returns the stored blob.
	b.Handle(ctx, request(t, "get_prefs", 3, nil))
	if d := decode[PrefsData](t, recv(t, b, "prefs")); string(d.Prefs) != blob {
		t.Fatalf("stored prefs = %s", d.Prefs)
	}

	// Empty and oversized blobs are rejected.
	a.Handle(ctx, request(t, "set_prefs", 4, PrefsData{}))
	if e := decode[ErrorData](t, recv(t, a, "error")); e.Code != "bad_request" {
		t.Fatalf("empty set_prefs error = %+v", e)
	}
	big := make([]byte, MaxPrefsBytes+16)
	for i := range big {
		big[i] = 'x'
	}
	big[0], big[len(big)-1] = '"', '"'
	a.Handle(ctx, request(t, "set_prefs", 5, PrefsData{Prefs: big}))
	if e := decode[ErrorData](t, recv(t, a, "error")); e.Code != "bad_request" {
		t.Fatalf("oversized set_prefs error = %+v", e)
	}

	// The rejected writes did not clobber the stored value.
	a.Handle(ctx, request(t, "get_prefs", 6, nil))
	if d := decode[PrefsData](t, recv(t, a, "prefs")); string(d.Prefs) != blob {
		t.Fatalf("prefs after rejected writes = %s", d.Prefs)
	}
}

func TestRulesFlow(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()
	a := h.NewSession()
	defer a.Close()
	b := h.NewSession()
	defer b.Close()

	// Nothing stored yet: an empty list (NOT null) and NO seeded marker —
	// the client may seed from its localStorage cache only in this state.
	a.Handle(ctx, request(t, "get_rules", 1, nil))
	if raw := recv(t, a, "rules"); !strings.Contains(string(raw.Data), `"rules":[]`) ||
		strings.Contains(string(raw.Data), `"seeded"`) {
		t.Fatalf("initial rules payload = %s", raw.Data)
	}

	// Setting from A acks A and pushes to B, not A. The in-progress empty
	// pattern is dropped from the canonical set, and so is a blank one —
	// stored, " " would match every message with a space on every device.
	rules := []Rule{
		{Pattern: "deploy", Network: "", ID: "r1"},
		{Pattern: "", Network: "", ID: "r2"},
		{Pattern: "release", Network: "libera", ID: "r3"},
		{Pattern: " \t ", Network: "", ID: "r4"},
	}
	a.Handle(ctx, request(t, "set_rules", 2, RulesData{Rules: rules}))
	recv(t, a, "ok")
	want := []Rule{rules[0], rules[2]}
	if d := decode[RulesData](t, recv(t, b, "rules")); !reflect.DeepEqual(d.Rules, want) || !d.Seeded {
		t.Fatalf("pushed rules = %+v", d)
	}

	// get_rules returns the stored set, now marked seeded.
	b.Handle(ctx, request(t, "get_rules", 3, nil))
	if d := decode[RulesData](t, recv(t, b, "rules")); !reflect.DeepEqual(d.Rules, want) || !d.Seeded {
		t.Fatalf("stored rules = %+v", d)
	}

	// Emptying the set keeps it SEEDED: "deleted everything" must stay
	// distinguishable from "never stored", or a stale device's cache
	// resurrects the deleted rules.
	a.Handle(ctx, request(t, "set_rules", 10, RulesData{Rules: []Rule{}}))
	recv(t, a, "ok")
	recv(t, b, "rules") // drain b's broadcast
	a.Handle(ctx, request(t, "get_rules", 11, nil))
	if d := decode[RulesData](t, recv(t, a, "rules")); len(d.Rules) != 0 || !d.Seeded {
		t.Fatalf("emptied rules = %+v", d)
	}
	// Restore the non-empty set for the assertions below.
	a.Handle(ctx, request(t, "set_rules", 12, RulesData{Rules: rules}))
	recv(t, a, "ok")
	recv(t, b, "rules")

	// Oversized inputs are rejected and do not clobber the stored set.
	a.Handle(ctx, request(t, "set_rules", 4, RulesData{Rules: make([]Rule, maxRules+1)}))
	if e := decode[ErrorData](t, recv(t, a, "error")); e.Code != "bad_request" {
		t.Fatalf("too-many-rules error = %+v", e)
	}
	a.Handle(ctx, request(t, "set_rules", 5, RulesData{Rules: []Rule{
		{Pattern: strings.Repeat("x", maxRulePatternChars+1)},
	}}))
	if e := decode[ErrorData](t, recv(t, a, "error")); e.Code != "bad_request" {
		t.Fatalf("long-pattern error = %+v", e)
	}
	a.Handle(ctx, request(t, "get_rules", 6, nil))
	if d := decode[RulesData](t, recv(t, a, "rules")); !reflect.DeepEqual(d.Rules, want) {
		t.Fatalf("rules after rejected writes = %+v", d.Rules)
	}

	// A corrupt stored blob degrades to mentions-only, not an error.
	if err := h.store.SetSetting(ctx, rulesKey, "{not json"); err != nil {
		t.Fatal(err)
	}
	a.Handle(ctx, request(t, "get_rules", 7, nil))
	if d := decode[RulesData](t, recv(t, a, "rules")); len(d.Rules) != 0 {
		t.Fatalf("rules from corrupt blob = %+v", d.Rules)
	}
}

func TestFiltersFlow(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()
	a := h.NewSession()
	defer a.Close()
	b := h.NewSession()
	defer b.Close()

	// Nothing stored: present-but-empty collections, NOT null, and no
	// seeded marker (the client may seed only in this state).
	a.Handle(ctx, request(t, "get_filters", 1, nil))
	if raw := recv(t, a, "filters"); !strings.Contains(string(raw.Data), `"ignores":{}`) ||
		!strings.Contains(string(raw.Data), `"mutes":[]`) ||
		strings.Contains(string(raw.Data), `"seeded"`) {
		t.Fatalf("initial filters payload = %s", raw.Data)
	}

	// Setting from A acks A and pushes the canonical (lowercased,
	// empties dropped) set to B, not A.
	a.Handle(ctx, request(t, "set_filters", 2, FiltersData{
		Ignores: map[string][]string{"libera": {"Bob", ""}, "oftc": {}},
		Mutes:   []string{"libera\n#noisy", ""},
	}))
	recv(t, a, "ok")
	want := FiltersData{Ignores: map[string][]string{"libera": {"bob"}}, Mutes: []string{"libera\n#noisy"}, Seeded: true}
	if d := decode[FiltersData](t, recv(t, b, "filters")); !reflect.DeepEqual(d, want) {
		t.Fatalf("pushed filters = %+v", d)
	}
	b.Handle(ctx, request(t, "get_filters", 3, nil))
	if d := decode[FiltersData](t, recv(t, b, "filters")); !reflect.DeepEqual(d, want) {
		t.Fatalf("stored filters = %+v", d)
	}

	// Oversized inputs are rejected and do not clobber the stored set.
	a.Handle(ctx, request(t, "set_filters", 4, FiltersData{Mutes: make([]string, maxMutes+1)}))
	if e := decode[ErrorData](t, recv(t, a, "error")); e.Code != "bad_request" {
		t.Fatalf("too-many-mutes error = %+v", e)
	}
	a.Handle(ctx, request(t, "set_filters", 5, FiltersData{
		Ignores: map[string][]string{"libera": {strings.Repeat("x", maxIgnoreNickChars+1)}},
	}))
	if e := decode[ErrorData](t, recv(t, a, "error")); e.Code != "bad_request" {
		t.Fatalf("long-nick error = %+v", e)
	}
	a.Handle(ctx, request(t, "get_filters", 6, nil))
	if d := decode[FiltersData](t, recv(t, a, "filters")); !reflect.DeepEqual(d, want) {
		t.Fatalf("filters after rejected writes = %+v", d)
	}

	// A corrupt stored blob degrades to nothing-filtered, not an error.
	if err := h.store.SetSetting(ctx, filtersKey, "{not json"); err != nil {
		t.Fatal(err)
	}
	a.Handle(ctx, request(t, "get_filters", 7, nil))
	if d := decode[FiltersData](t, recv(t, a, "filters")); len(d.Ignores) != 0 || len(d.Mutes) != 0 {
		t.Fatalf("filters from corrupt blob = %+v", d)
	}
}

func TestPaginatedBackfill(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event, 8), name: "libera", nick: "AlteredParadox", pageSize: 2}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	h.expectHistory("libera", "#go", histAfter) // the resume the first batch answers
	s := h.NewSession()
	defer s.Close()

	ev := func(line string) irc.Event {
		return irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
	}
	fullBatch := func(ref string, sec int) {
		conn.ch <- ev(fmt.Sprintf(":srv BATCH +%s chathistory #go", ref))
		conn.ch <- ev(fmt.Sprintf("@batch=%s;msgid=%sa;time=2026-07-15T00:00:%02d.000Z :bob!u@h PRIVMSG #go :a", ref, ref, sec))
		conn.ch <- ev(fmt.Sprintf("@batch=%s;msgid=%sb;time=2026-07-15T00:00:%02d.500Z :bob!u@h PRIVMSG #go :b", ref, ref, sec))
		conn.ch <- ev(fmt.Sprintf(":srv BATCH -%s", ref))
		recv(t, s, "history_changed", "event", "state")
	}
	waitReqs := func(n int, what string) []string {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for len(conn.histReqs()) < n && time.Now().Before(deadline) {
			time.Sleep(2 * time.Millisecond)
		}
		got := conn.histReqs()
		if len(got) != n {
			t.Fatalf("%s: requests = %v, want %d", what, got, n)
		}
		return got
	}

	// A full replay page means the gap may extend past it: closing the
	// batch requests the next page, anchored at the batch's own newest
	// message (time + msgid), not at whatever the store holds.
	fullBatch("r1", 2)
	want := fmt.Sprintf("#go@%d@r1b", time.Date(2026, 7, 15, 0, 0, 2, 500e6, time.UTC).UnixMilli())
	if got := waitReqs(1, "after full page"); got[0] != want {
		t.Fatalf("follow-up = %q, want %q", got[0], want)
	}

	// A partial page is NOT the end (servers "MAY return more or fewer"
	// messages than the limit): it is followed too. An empty page ends
	// pagination.
	conn.ch <- ev(":srv BATCH +r2 chathistory #go")
	conn.ch <- ev("@batch=r2;msgid=r2a;time=2026-07-15T00:00:03.000Z :bob!u@h PRIVMSG #go :three")
	conn.ch <- ev(":srv BATCH -r2")
	recv(t, s, "history_changed", "event")
	waitReqs(2, "after partial page")
	conn.ch <- ev(":srv BATCH +r3 chathistory #go")
	conn.ch <- ev(":srv BATCH -r3")
	recv(t, s, "history_changed", "event")
	waitReqs(2, "after empty page")

	// Follow-ups are bounded per target and connection. (The empty page
	// ended that resume; these answer a new one.)
	h.expectHistory("libera", "#go", histAfter)
	for i := 0; i < 15; i++ {
		fullBatch(fmt.Sprintf("b%d", i), 10+i)
	}
	waitReqs(maxBackfillPages, "at the page cap")

	// A new connection restores the pagination budget. The reset rides on
	// StateConnecting — NOT StateRegistered, which the read loop can race
	// (a batch opened between the two events must not be erased).
	conn.ch <- irc.Event{Network: "libera", Kind: irc.EventState, State: irc.StateConnecting, Time: time.Now()}
	conn.ch <- irc.Event{Network: "libera", Kind: irc.EventState, State: irc.StateRegistered, Time: time.Now()}
	// Wait until the hub has processed both (the reset clears what is
	// awaited too), then the resume this batch answers.
	recv(t, s, "state", "history_changed", "event")
	recv(t, s, "state", "history_changed", "event")
	h.expectHistory("libera", "#go", histAfter)
	fullBatch("fresh", 50)
	waitReqs(maxBackfillPages+1, "after re-registration")
}

// The welcome-burst end can legitimately arrive BEFORE StateRegistered on the
// event channel — the manager's read loop starts before that event is emitted
// — so post-registration sync must fire on either order, exactly once.
func TestSyncOrderIndependent(t *testing.T) {
	h := newTestHub(t)
	if err := h.store.AddMonitor(context.Background(), "libera", "alice"); err != nil {
		t.Fatal(err)
	}
	conn := &fakeConn{ch: make(chan irc.Event, 8), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)

	conn.ch <- irc.Event{Network: "libera", Kind: irc.EventState, State: irc.StateConnecting}
	conn.ch <- irc.Event{
		Network: "libera", Kind: irc.EventMessage,
		Msg: ircv4.MustParseMessage(":srv 422 AlteredParadox :No MOTD"), Time: time.Now(),
	}
	conn.ch <- irc.Event{Network: "libera", Kind: irc.EventState, State: irc.StateRegistered}
	deadline := time.Now().Add(5 * time.Second)
	for len(conn.monitoredNicks()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("sync never started with 422 preceding StateRegistered")
		}
		time.Sleep(2 * time.Millisecond)
	}

	// A second 376 on the same connection (a user /motd) must not re-sync.
	conn.ch <- irc.Event{
		Network: "libera", Kind: irc.EventMessage,
		Msg: ircv4.MustParseMessage(":srv 376 AlteredParadox :End of /MOTD"), Time: time.Now(),
	}
	waitForNetwork(t, h, "libera") // flush: any re-sync would have queued by now
	time.Sleep(20 * time.Millisecond)
	if got := conn.monitoredNicks(); len(got) != 1 {
		t.Fatalf("monitor re-established more than once: %v", got)
	}
}

// A chathistory batch opened between StateConnecting and StateRegistered (the
// read loop starts first, so this is a real ordering) must survive
// StateRegistered: the old second reset erased it, reclassifying its replayed
// lines as live traffic.
func TestRegisteredDoesNotEraseOpenBatch(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event, 8), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	defer s.Close()

	ev := func(line string) irc.Event {
		return irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
	}
	conn.ch <- irc.Event{Network: "libera", Kind: irc.EventState, State: irc.StateConnecting}
	conn.ch <- ev(":srv BATCH +early chathistory #go")
	conn.ch <- irc.Event{Network: "libera", Kind: irc.EventState, State: irc.StateRegistered}
	conn.ch <- ev("@batch=early;msgid=e1;time=2026-07-15T00:00:01.000Z :bob!u@h PRIVMSG #go :replayed")
	conn.ch <- ev(":srv BATCH -early")

	// Replay semantics: no live "event" push, but a history_changed hint on
	// close. Seeing "event" here means the batch was erased at StateRegistered.
	env := recv(t, s, "history_changed", "state")
	data := decode[HistoryChangedData](t, env)
	if data.Buffer != "#go" {
		t.Fatalf("history_changed buffer = %q", data.Buffer)
	}
	msgs, err := h.store.Latest(context.Background(), "libera", "#go", 10)
	if err != nil || len(msgs) != 1 || msgs[0].MsgID != "e1" {
		t.Fatalf("replayed message not persisted: %v %v", msgs, err)
	}
}

func TestServerInfoFlow(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event, 8), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	defer s.Close()

	ev := func(line string) irc.Event {
		return irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
	}

	// Error numerics forward as server_info lines (WHOIS itself is tested
	// separately — it accumulates into a whois card).
	conn.ch <- ev(":srv 401 AlteredParadox ghost :No such nick/channel")
	if info := decode[ServerInfoData](t, recv(t, s, "server_info")); info.Text != "ghost No such nick/channel" {
		t.Fatalf("error info = %+v", info)
	}

	// Connect-time noise (LUSERS, ISUPPORT) is not forwarded, and MOTD is
	// gated until a client actually asks for it.
	conn.ch <- ev(":srv 251 AlteredParadox :There are 5 users")
	conn.ch <- ev(":srv 375 AlteredParadox :- message of the day -")
	conn.ch <- ev(":srv 372 AlteredParadox :- welcome")
	conn.ch <- ev(":srv 376 AlteredParadox :End of /MOTD")
	expectSilence(t, s)

	// /motd opens the gate; the end numeric closes it again.
	s.Handle(ctx, request(t, "command", 1, CommandData{Network: "libera", Command: "MOTD", Params: nil}))
	recv(t, s, "ok")
	conn.ch <- ev(":srv 375 AlteredParadox :- message of the day -")
	conn.ch <- ev(":srv 372 AlteredParadox :- welcome")
	conn.ch <- ev(":srv 376 AlteredParadox :End of /MOTD")
	if info := decode[ServerInfoData](t, recv(t, s, "server_info")); info.Text != "- message of the day -" {
		t.Fatalf("motd line 1 = %+v", info)
	}
	recv(t, s, "server_info")
	recv(t, s, "server_info")
	conn.ch <- ev(":srv 372 AlteredParadox :- late line after the gate closed")
	expectSilence(t, s)

	// A targeted /motd naming a nonexistent server terminates with 402, not
	// 376/422 — the error must consume the gate, or the next unsolicited
	// MOTD burst would be forwarded as if requested.
	s.Handle(ctx, request(t, "command", 9, CommandData{Network: "libera", Command: "MOTD", Params: []string{"no.such.server"}}))
	recv(t, s, "ok")
	conn.ch <- ev(":srv 402 AlteredParadox no.such.server :No such server")
	recv(t, s, "server_info") // the error itself is shown
	conn.ch <- ev(":srv 375 AlteredParadox :- message of the day -")
	conn.ch <- ev(":srv 376 AlteredParadox :End of /MOTD")
	expectSilence(t, s)

	// An UNRELATED 402 (e.g. a /whois routed via a bad server) must NOT eat a
	// plain /motd's pending gate: its reply still forwards afterwards.
	s.Handle(ctx, request(t, "command", 10, CommandData{Network: "libera", Command: "MOTD", Params: nil}))
	recv(t, s, "ok")
	conn.ch <- ev(":srv 402 AlteredParadox some.other.server :No such server")
	recv(t, s, "server_info") // the unrelated error forwards
	conn.ch <- ev(":srv 375 AlteredParadox :- message of the day -")
	conn.ch <- ev(":srv 376 AlteredParadox :End of /MOTD")
	if info := decode[ServerInfoData](t, recv(t, s, "server_info")); info.Text != "- message of the day -" {
		t.Fatalf("motd after unrelated 402 = %+v (gate wrongly consumed)", info)
	}
	recv(t, s, "server_info") // the 376 line

	// A /motd interrupted by a disconnect must NOT leave the gate armed: the
	// next connection's unsolicited registration MOTD would be forwarded as
	// if requested.
	s.Handle(ctx, request(t, "command", 2, CommandData{Network: "libera", Command: "MOTD", Params: nil}))
	recv(t, s, "ok")
	conn.ch <- irc.Event{Network: "libera", Kind: irc.EventState, State: irc.StateDisconnected, Time: time.Now()}
	recv(t, s, "state")
	conn.ch <- irc.Event{Network: "libera", Kind: irc.EventState, State: irc.StateConnecting, Time: time.Now()}
	recv(t, s, "state")
	conn.ch <- irc.Event{Network: "libera", Kind: irc.EventState, State: irc.StateRegistered, Time: time.Now()}
	recv(t, s, "state")
	conn.ch <- ev(":srv 375 AlteredParadox :- message of the day -")
	conn.ch <- ev(":srv 372 AlteredParadox :- reconnect burst, unsolicited")
	conn.ch <- ev(":srv 376 AlteredParadox :End of /MOTD")
	expectSilence(t, s)
}

func TestCommandAllowlistAdditions(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	defer s.Close()

	ok := []CommandData{
		{Network: "libera", Command: "WHOIS", Params: []string{"alice"}},
		{Network: "libera", Command: "AWAY", Params: nil}, // zero params: back from away
		{Network: "libera", Command: "AWAY", Params: []string{"gone fishing"}},
		{Network: "libera", Command: "MODE", Params: []string{"#go", "+o", "alice"}},
		{Network: "libera", Command: "KICK", Params: []string{"#go", "alice", "spamming the channel"}},
		{Network: "libera", Command: "NOTICE", Params: []string{"alice", "psst over here"}},
		{Network: "libera", Command: "LIST", Params: nil},
	}
	for i, d := range ok {
		s.Handle(ctx, request(t, "command", int64(i+1), d))
		if env := recv(t, s, "ok", "server_info"); env.Seq != int64(i+1) {
			t.Fatalf("%s: seq = %d", d.Command, env.Seq)
		}
	}

	bad := []CommandData{
		{Network: "libera", Command: "QUIT", Params: nil},                          // never allowed
		{Network: "libera", Command: "PRIVMSG", Params: []string{"#go", "x"}},      // use "send"
		{Network: "libera", Command: "KICK", Params: []string{"#go"}},              // too few
		{Network: "libera", Command: "MODE", Params: []string{"#go", "+o o", "x"}}, // space mid-param
		{Network: "libera", Command: "WHOIS", Params: []string{"a", "b", "c"}},     // too many
	}
	for i, d := range bad {
		s.Handle(ctx, request(t, "command", int64(100+i), d))
		if e := decode[ErrorData](t, recv(t, s, "error")); e.Code != "bad_request" {
			t.Fatalf("%s: error = %+v", d.Command, e)
		}
	}
}

func TestInviteSurfaced(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event, 4), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	defer s.Close()

	ev := func(line string) irc.Event {
		return irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
	}

	// A direct invite names "you".
	conn.ch <- ev(":alice!u@h INVITE AlteredParadox #secret")
	if info := decode[ServerInfoData](t, recv(t, s, "server_info")); info.Text != "alice invited you to #secret" {
		t.Fatalf("direct invite = %+v", info)
	}

	// invite-notify: someone else being invited is shown by nick.
	conn.ch <- ev(":alice!u@h INVITE bob #secret")
	if info := decode[ServerInfoData](t, recv(t, s, "server_info")); info.Text != "alice invited bob to #secret" {
		t.Fatalf("third-party invite = %+v", info)
	}
}

func TestStandardRepliesSurfaced(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event, 4), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	defer s.Close()

	conn.ch <- irc.Event{Network: "libera", Kind: irc.EventMessage, Time: time.Now(),
		Msg: ircv4.MustParseMessage(":srv FAIL REHASH CONFIG_BAD :Invalid config")}
	info := decode[ServerInfoData](t, recv(t, s, "server_info"))
	if info.Text != "fail: REHASH CONFIG_BAD Invalid config" {
		t.Fatalf("FAIL = %+v", info)
	}
	conn.ch <- irc.Event{Network: "libera", Kind: irc.EventMessage, Time: time.Now(),
		Msg: ircv4.MustParseMessage(":srv WARN * INVALID_UTF8 :Message dropped")}
	if info := decode[ServerInfoData](t, recv(t, s, "server_info")); info.Text != "warn: * INVALID_UTF8 Message dropped" {
		t.Fatalf("WARN = %+v", info)
	}
}

func TestQuitNickScrollback(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event, 8), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	defer s.Close()

	ev := func(line string, affected ...string) irc.Event {
		return irc.Event{
			Network: "libera", Kind: irc.EventMessage,
			Msg: ircv4.MustParseMessage(line), Affected: affected, Time: time.Now(),
		}
	}

	// A PM from alice opens a query buffer under her nick's casing.
	conn.ch <- ev(":Alice!u@h PRIVMSG AlteredParadox :psst")
	recv(t, s, "event")

	// Live QUIT: a line lands in each shared channel AND the open query
	// (found case-insensitively), each pushed live.
	conn.ch <- ev(":alice!u@h QUIT :gone fishing", "#go", "#rust")
	seen := map[string]bool{}
	for i := 0; i < 3; i++ {
		got := decode[EventData](t, recv(t, s, "event", "members_changed"))
		if got.Command != "QUIT" {
			t.Fatalf("push %d = %+v", i, got)
		}
		seen[got.Buffer] = true
	}
	if !seen["#go"] || !seen["#rust"] || !seen["Alice"] {
		t.Fatalf("QUIT buffers = %v", seen)
	}
	if msgs, _ := h.store.Latest(ctx, "libera", "#go", 5); countRaw(msgs, "QUIT") != 1 {
		t.Fatalf("#go store: %+v", msgs)
	}

	// Live NICK renders per channel too.
	conn.ch <- ev(":bob!u@h NICK bobby", "#go")
	if got := decode[EventData](t, recv(t, s, "event", "members_changed")); got.Command != "NICK" || got.Buffer != "#go" {
		t.Fatalf("NICK push = %+v", got)
	}

	// Replayed QUIT (chathistory + event-playback): persisted to the
	// batch's target only, no live push, deduplicated by msgid.
	conn.ch <- ev(":srv BATCH +r1 chathistory #go")
	conn.ch <- ev("@batch=r1;msgid=q1;time=2026-07-16T00:00:01.000Z :carol!u@h QUIT :netsplit")
	conn.ch <- ev("@batch=r1;msgid=q1;time=2026-07-16T00:00:01.000Z :carol!u@h QUIT :netsplit") // overlap
	conn.ch <- ev(":srv BATCH -r1")
	recv(t, s, "history_changed", "event", "members_changed")
	msgs, _ := h.store.Latest(ctx, "libera", "#go", 10)
	if countRaw(msgs, "carol") != 1 {
		t.Fatalf("replayed QUIT rows = %d, want 1 (deduped): %+v", countRaw(msgs, "carol"), msgs)
	}
	expectSilence(t, s)
}

func countRaw(msgs []store.Message, sub string) int {
	n := 0
	for _, m := range msgs {
		if strings.Contains(m.Raw, sub) {
			n++
		}
	}
	return n
}

func TestWhoisAccumulation(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event, 16), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	defer s.Close()

	ev := func(line string) irc.Event {
		return irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
	}

	// A full WHOIS reply produces nothing until 318, then one card.
	conn.ch <- ev(":srv 311 AlteredParadox alice ~auser example.org * :Alice A.")
	conn.ch <- ev(":srv 319 AlteredParadox alice :@#go +#rust")
	conn.ch <- ev(":srv 312 AlteredParadox alice hub.libera.chat :Libera hub")
	conn.ch <- ev(":srv 330 AlteredParadox alice alicelogin :is logged in as")
	conn.ch <- ev(":srv 338 AlteredParadox alice 203.0.113.5 :actually using host")
	conn.ch <- ev(":srv 671 AlteredParadox alice :is using a secure connection")
	conn.ch <- ev(":srv 317 AlteredParadox alice 42 1700000000 :seconds idle, signon time")
	conn.ch <- ev(":srv 301 AlteredParadox alice :gone fishing")
	conn.ch <- ev(":srv 318 AlteredParadox alice :End of /WHOIS list")

	w := decode[WhoisData](t, recv(t, s, "whois"))
	want := WhoisData{
		Network: "libera", Nick: "alice", User: "~auser", Host: "example.org",
		Realname: "Alice A.", Account: "alicelogin", Server: "hub.libera.chat",
		Channels: "@#go +#rust", Away: "gone fishing", Actual: "203.0.113.5",
		Idle: 42, Signon: 1700000000, Secure: true,
	}
	if !reflect.DeepEqual(w, want) {
		t.Fatalf("whois card = %+v\n         want %+v", w, want)
	}

	// A standalone away (no whois open) still forwards as server_info.
	conn.ch <- ev(":srv 301 AlteredParadox bob :busy")
	if info := decode[ServerInfoData](t, recv(t, s, "server_info")); info.Text != "bob busy" {
		t.Fatalf("standalone away = %+v", info)
	}

	// 318 with no accumulator is silently dropped.
	conn.ch <- ev(":srv 318 AlteredParadox nobody :End of /WHOIS list")
	expectSilence(t, s)
}

// A heavily-joined user's channel list spans several RPL_WHOISCHANNELS (319)
// replies; the accumulator must APPEND them, not let each overwrite the last
// (which would leave the card showing only the final chunk's channels).
func TestWhoisChannelsMultiChunk(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event, 16), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	defer s.Close()

	ev := func(line string) irc.Event {
		return irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
	}
	conn.ch <- ev(":srv 311 AlteredParadox alice ~auser example.org * :Alice A.")
	conn.ch <- ev(":srv 319 AlteredParadox alice :@#go +#rust")
	conn.ch <- ev(":srv 319 AlteredParadox alice :#zig #odin")
	conn.ch <- ev(":srv 318 AlteredParadox alice :End of /WHOIS list")

	w := decode[WhoisData](t, recv(t, s, "whois"))
	if w.Channels != "@#go +#rust #zig #odin" {
		t.Fatalf("multi-chunk 319 channels = %q, want %q", w.Channels, "@#go +#rust #zig #odin")
	}
}

// Real servers (Ergo among them) send the WHOIS detail numerics with the
// target's CANONICAL spelling but echo the CLIENT'S requested spelling in
// the 318 terminator. The accumulator must correlate the two under the
// connection's casemapping fold — keyed by exact spelling, /whois ALICE for
// canonical Alice would strand the card and the client would never see it.
func TestWhoisMixedCaseFlushes(t *testing.T) {
	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event, 16), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	defer s.Close()

	ev := func(line string) irc.Event {
		return irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
	}

	// /whois ALICE: details arrive canonical, 301 and 318 echo the request.
	conn.ch <- ev(":srv 311 AlteredParadox Alice ~auser example.org * :Alice A.")
	conn.ch <- ev(":srv 301 AlteredParadox ALICE :gone fishing")
	conn.ch <- ev(":srv 318 AlteredParadox ALICE :End of /WHOIS list")
	w := decode[WhoisData](t, recv(t, s, "whois"))
	if w.Nick != "Alice" || w.Away != "gone fishing" {
		t.Fatalf("mixed-case whois card = %+v; want canonical Nick with away folded in", w)
	}

	// rfc1459 folds []\~ as well as letters: nick[a and nick{a correlate.
	conn.ch <- ev(":srv 311 AlteredParadox nick[a ~u h * :real")
	conn.ch <- ev(":srv 318 AlteredParadox NICK{A :End of /WHOIS list")
	if w := decode[WhoisData](t, recv(t, s, "whois")); w.Nick != "nick[a" {
		t.Fatalf("rfc1459-special whois card = %+v", w)
	}

	// Both cards flushed — a repeat terminator has nothing left to consume.
	conn.ch <- ev(":srv 318 AlteredParadox alice :End of /WHOIS list")
	expectSilence(t, s)
}

// Concurrent hub sessions are capped; the next NewSession returns nil so
// the transport can reject the upgrade.
func TestHubSessionCap(t *testing.T) {
	h := newTestHub(t)
	var sessions []*Session
	for i := 0; i < maxHubSessions; i++ {
		s := h.NewSession()
		if s == nil {
			t.Fatalf("NewSession returned nil at %d, before the cap", i)
		}
		sessions = append(sessions, s)
	}
	if h.NewSession() != nil {
		t.Fatal("NewSession over the cap returned a session, want nil")
	}
	// Closing one frees a slot.
	sessions[0].Close()
	if s := h.NewSession(); s == nil {
		t.Fatal("NewSession after a Close returned nil")
	} else {
		s.Close()
	}
	for _, s := range sessions[1:] {
		s.Close()
	}
}

// TestHubBudgetEvictsTheBacklogHolder: when the GLOBAL outbound budget is
// exhausted, the session holding the backlog is the one disconnected as
// "too slow" — not whichever session happened to ask for the next frame.
// Before, the requester was dropped even with an empty queue: a session's
// own response could kick it out for another tab's backlog, and broadcast
// walked sessions in map order so the victim was random.
func TestHubBudgetEvictsTheBacklogHolder(t *testing.T) {
	frameLen := func(env Envelope) int64 {
		b, err := json.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		return int64(len(b))
	}
	backlog := envelope("event", 0, strings.Repeat("x", 200))
	small := envelope("event", 0, "small")
	isDone := func(s *Session) bool {
		select {
		case <-s.Done():
			return true
		default:
			return false
		}
	}

	t.Run("own response", func(t *testing.T) {
		h := newTestHub(t)
		h.sessionQueueBytes = 1 << 20
		h.hubQueueBytes = frameLen(backlog) + frameLen(small) - 1 // room for one, not both
		slow := h.NewSession()
		defer slow.Close()
		fast := h.NewSession()
		defer fast.Close()
		slow.push(backlog) // never drained
		fast.push(small)   // its own request's response
		if isDone(fast) {
			t.Fatal("the session with an empty queue was disconnected for another one's backlog")
		}
		if !isDone(slow) {
			t.Fatal("the session holding the backlog survived")
		}
		q := <-fast.Outbound()
		if int64(len(q.Data)) != frameLen(small) {
			t.Fatalf("fast queued %d bytes, want its %d-byte response", len(q.Data), frameLen(small))
		}
		q.Release()
		if got := h.queuedBytes.Load(); got != 0 {
			t.Fatalf("hub bytes after eviction + release = %d, want 0 (release-once accounting broken)", got)
		}
	})

	t.Run("broadcast", func(t *testing.T) {
		h := newTestHub(t)
		h.sessionQueueBytes = 1 << 20
		// Room for the backlog plus small frames for every fast session but
		// one: the last fast session to be visited is refused.
		const fast = 8
		h.hubQueueBytes = frameLen(backlog) + (fast-1)*frameLen(small)
		slow := h.NewSession()
		defer slow.Close()
		var fasts []*Session
		for i := 0; i < fast; i++ {
			s := h.NewSession()
			defer s.Close()
			fasts = append(fasts, s)
		}
		slow.push(backlog)
		h.broadcast(small)
		if !isDone(slow) {
			t.Fatal("the session holding the backlog survived the broadcast")
		}
		for i, s := range fasts {
			if isDone(s) {
				t.Fatalf("fast session %d was disconnected for the slow one's backlog", i)
			}
			q := <-s.Outbound()
			if int64(len(q.Data)) != frameLen(small) {
				t.Fatalf("fast session %d queued %d bytes, want the %d-byte broadcast", i, len(q.Data), frameLen(small))
			}
			q.Release()
		}
		if got := h.queuedBytes.Load(); got != 0 {
			t.Fatalf("hub bytes after all releases = %d, want 0", got)
		}
	})
}
