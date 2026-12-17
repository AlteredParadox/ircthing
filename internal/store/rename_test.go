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

package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func renameStore(t *testing.T) (*Store, context.Context) {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "rn.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, context.Background()
}

func addMsg(t *testing.T, s *Store, buffer, msgid string, ms int64) {
	t.Helper()
	if _, err := s.Append(context.Background(), "libera", buffer, Message{
		Time: time.UnixMilli(ms), MsgID: msgid, Sender: "bob", Command: "PRIVMSG", Raw: ":bob!u@h PRIVMSG " + buffer + " :" + msgid, Text: msgid,
	}); err != nil {
		t.Fatal(err)
	}
}

func msgIDs(t *testing.T, s *Store, buffer string) string {
	t.Helper()
	msgs, err := s.Latest(context.Background(), "libera", buffer, 50)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range msgs {
		ids = append(ids, m.MsgID)
	}
	return strings.Join(ids, ",")
}

// A rename to a free name keeps the buffer — history, read marker,
// reactions — under the new name; a case-only rename is the same buffer.
func TestRenameBufferInPlace(t *testing.T) {
	s, ctx := renameStore(t)
	addMsg(t, s, "#boaring", "a", 1000)
	addMsg(t, s, "#boaring", "b", 2000)
	if err := s.SetReadMarker(ctx, "libera", "#boaring", time.UnixMilli(1500)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetReaction(ctx, "libera", "#boaring", "a", "alice", "👍", time.UnixMilli(3000), true); err != nil {
		t.Fatal(err)
	}

	renamed, err := s.RenameBuffer(ctx, "libera", "#BOARING", "#boring", strings.ToLower)
	if err != nil || !renamed {
		t.Fatalf("rename = %v, %v", renamed, err)
	}
	if got := msgIDs(t, s, "#boring"); got != "a,b" {
		t.Fatalf("#boring holds %q, want a,b", got)
	}
	// Rows read back — including from the hot ring, which cached them under
	// the old name — are labelled with the new one.
	rows, err := s.Latest(ctx, "libera", "#boring", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range rows {
		if m.Target != "#boring" {
			t.Fatalf("message %s reads back with Target %q, want #boring", m.MsgID, m.Target)
		}
	}
	if got := msgIDs(t, s, "#boaring"); got != "" {
		t.Fatalf("old name still holds %q", got)
	}
	if mk, _ := s.ReadMarker(ctx, "libera", "#boring"); mk.UnixMilli() != 1500 {
		t.Fatalf("read marker = %v, want it carried over", mk)
	}
	if r, _ := s.ReactionsFor(ctx, "libera", "#boring", []string{"a"}); len(r["a"]) != 1 {
		t.Fatalf("reactions = %+v, want them carried over", r)
	}
	// New messages keep landing in the renamed buffer.
	addMsg(t, s, "#boring", "c", 4000)
	if got := msgIDs(t, s, "#boring"); got != "a,b,c" {
		t.Fatalf("after an append: %q", got)
	}

	// Case-only rename: the same buffer, respelled.
	if renamed, err := s.RenameBuffer(ctx, "libera", "#boring", "#Boring", strings.ToLower); err != nil || !renamed {
		t.Fatalf("case-only rename = %v, %v", renamed, err)
	}
	if name, ok, _ := s.FindBuffer(ctx, "libera", "#boring", strings.ToLower); !ok || name != "#Boring" {
		t.Fatalf("stored spelling = %q, %v; want #Boring", name, ok)
	}
	if got := msgIDs(t, s, "#Boring"); got != "a,b,c" {
		t.Fatalf("after the case-only rename: %q", got)
	}

	// Nothing stored under the old name: nothing to rename.
	if renamed, err := s.RenameBuffer(ctx, "libera", "#nowhere", "#else", strings.ToLower); err != nil || renamed {
		t.Fatalf("rename of an unknown buffer = %v, %v", renamed, err)
	}
}

// A rename onto a name another buffer already holds merges into it: each
// message once, the newer read marker, reactions from both, and the source
// buffer gone.
func TestRenameBufferMergesIntoExisting(t *testing.T) {
	s, ctx := renameStore(t)
	addMsg(t, s, "#new", "old1", 1000) // history from an earlier life of the name
	addMsg(t, s, "#new", "dup", 2000)
	addMsg(t, s, "#old", "dup", 2000) // the same message, also held by the source
	addMsg(t, s, "#old", "x", 3000)
	addMsg(t, s, "#old", "y", 4000)
	for buffer, ms := range map[string]int64{"#new": 1000, "#old": 3500} {
		if err := s.SetReadMarker(ctx, "libera", buffer, time.UnixMilli(ms)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.SetReaction(ctx, "libera", "#old", "x", "alice", "👍", time.UnixMilli(5000), true); err != nil {
		t.Fatal(err)
	}

	renamed, err := s.RenameBuffer(ctx, "libera", "#old", "#new", strings.ToLower)
	if err != nil || !renamed {
		t.Fatalf("rename = %v, %v", renamed, err)
	}
	if got := msgIDs(t, s, "#new"); got != "old1,dup,x,y" {
		t.Fatalf("merged buffer holds %q, want old1,dup,x,y", got)
	}
	if _, ok, _ := s.FindBuffer(ctx, "libera", "#old", strings.ToLower); ok {
		t.Fatal("the source buffer still exists")
	}
	if mk, _ := s.ReadMarker(ctx, "libera", "#new"); mk.UnixMilli() != 3500 {
		t.Fatalf("read marker = %v, want the newer of the two (3500)", mk.UnixMilli())
	}
	if r, _ := s.ReactionsFor(ctx, "libera", "#new", []string{"x"}); len(r["x"]) != 1 {
		t.Fatalf("reactions = %+v, want the source's carried over", r)
	}
	// The moved rows are still searchable.
	hits, err := s.Search(ctx, SearchOptions{Network: "libera", Target: "#new", Query: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].MsgID != "x" {
		t.Fatalf("search in the merged buffer = %+v", hits)
	}
}
