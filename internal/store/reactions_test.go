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
	"reflect"
	"strings"
	"testing"
	"time"
)

func reactionStore(t *testing.T) (*Store, context.Context) {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "r.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	ctx := context.Background()
	for i, id := range []string{"m1", "m2"} {
		if _, err := s.Append(ctx, "libera", "#go", Message{
			Time: time.UnixMilli(int64(1000 * (i + 1))), MsgID: id, Sender: "bob", Command: "PRIVMSG", Raw: ":bob!u@h PRIVMSG #go :" + id,
		}); err != nil {
			t.Fatal(err)
		}
	}
	return s, ctx
}

// Reactions are per (message, sender, reaction): adding twice or removing
// what is not there changes nothing, and reads come back grouped by
// reaction in the order first given.
func TestReactionsAddRemoveAndRead(t *testing.T) {
	s, ctx := reactionStore(t)
	at := time.UnixMilli(5000)
	set := func(msgid, sender, reaction string, add bool) bool {
		t.Helper()
		changed, err := s.SetReaction(ctx, "libera", "#go", msgid, sender, reaction, at, add)
		if err != nil {
			t.Fatal(err)
		}
		at = at.Add(time.Millisecond)
		return changed
	}
	steps := []struct {
		msgid, sender, reaction string
		add, want               bool
	}{
		{"m1", "alice", "👍", true, true},
		{"m1", "alice", "👍", true, false}, // already there
		{"m1", "carol", "👍", true, true},
		{"m1", "alice", "lol", true, true},
		{"m2", "alice", "👍", true, true},
		{"m1", "dave", "👍", false, false}, // never reacted
		{"m1", "carol", "👍", false, true},
		{"nope", "alice", "👍", true, false}, // no such message in the buffer
		{"m1", "alice", "", true, false},
		{"m1", "alice", strings.Repeat("x", MaxReactionBytes+1), true, false},
		{"m1", "alice", "bad\x01", true, false},
	}
	for i, st := range steps {
		if got := set(st.msgid, st.sender, st.reaction, st.add); got != st.want {
			t.Fatalf("step %d %+v: changed = %v, want %v", i, st, got, st.want)
		}
	}
	got, err := s.ReactionsFor(ctx, "libera", "#go", []string{"m1", "m2", "absent"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]Reaction{
		"m1": {{Reaction: "👍", Senders: []string{"alice"}}, {Reaction: "lol", Senders: []string{"alice"}}},
		"m2": {{Reaction: "👍", Senders: []string{"alice"}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("reactions = %+v\n     want %+v", got, want)
	}
	// Unknown buffers and empty lookups are empty, not errors.
	if got, err := s.ReactionsFor(ctx, "libera", "#nowhere", []string{"m1"}); err != nil || len(got) != 0 {
		t.Fatalf("unknown buffer: %v, %v", got, err)
	}
	if got, err := s.ReactionsFor(ctx, "libera", "#go", nil); err != nil || got != nil {
		t.Fatalf("no msgids: %v, %v", got, err)
	}
}

// One message cannot collect reactions without limit.
func TestReactionsPerMessageBound(t *testing.T) {
	s, ctx := reactionStore(t)
	for i := 0; i < maxReactionsPerMessage+10; i++ {
		if _, err := s.SetReaction(ctx, "libera", "#go", "m1", "nick"+strings.Repeat("x", i%7)+string(rune('a'+i%26))+string(rune('a'+i/26)), "👍", time.UnixMilli(int64(i)), true); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := s.ReactionsFor(ctx, "libera", "#go", []string{"m1"})
	if n := len(got["m1"][0].Senders); n != maxReactionsPerMessage {
		t.Fatalf("stored %d reactions on one message, want the bound %d", n, maxReactionsPerMessage)
	}
}

// Reactions go with their buffer, and those whose parent message was pruned
// are swept.
func TestReactionsFollowDeletion(t *testing.T) {
	s, ctx := reactionStore(t)
	for _, id := range []string{"m1", "m2"} {
		if _, err := s.SetReaction(ctx, "libera", "#go", id, "alice", "👍", time.UnixMilli(9000), true); err != nil {
			t.Fatal(err)
		}
	}
	count := func() (n int) {
		t.Helper()
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM reactions`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// The parent of m1's reaction disappears (as retention would do it).
	if _, err := s.db.ExecContext(ctx, `DELETE FROM messages WHERE msgid = 'm1'`); err != nil {
		t.Fatal(err)
	}
	if err := s.pruneOrphanReactions(ctx); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 1 {
		t.Fatalf("after the orphan sweep: %d reactions, want 1 (m2's)", n)
	}
	if err := s.DeleteBuffer(ctx, "libera", "#go"); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 0 {
		t.Fatalf("after deleting the buffer: %d reactions, want 0", n)
	}
}

// Reaction events are ordered by their own time, not by arrival. A reaction
// withdrawn live must not come back when an OLDER "react" for it arrives
// afterwards — in replayed history after a reconnect, or in an older page
// fetched on request that does not contain the later withdrawal.
func TestReactionsNewestEventWins(t *testing.T) {
	s, ctx := reactionStore(t)
	apply := func(sender string, ms int64, add bool) bool {
		t.Helper()
		changed, err := s.SetReaction(ctx, "libera", "#go", "m1", sender, "👍", time.UnixMilli(ms), add)
		if err != nil {
			t.Fatal(err)
		}
		return changed
	}
	live := func() int {
		t.Helper()
		got, err := s.ReactionsFor(ctx, "libera", "#go", []string{"m1"})
		if err != nil {
			t.Fatal(err)
		}
		if len(got["m1"]) == 0 {
			return 0
		}
		return len(got["m1"][0].Senders)
	}

	// React at 10, withdraw at 20, then the react from 10 is replayed.
	if !apply("alice", 10, true) || !apply("alice", 20, false) {
		t.Fatal("live react then unreact did not both register")
	}
	if apply("alice", 10, true) || apply("alice", 15, true) || live() != 0 {
		t.Fatalf("an older react resurrected a withdrawn reaction (live = %d)", live())
	}
	// A genuinely newer react does bring it back; replaying it changes nothing.
	if !apply("alice", 30, true) || apply("alice", 30, true) || live() != 1 {
		t.Fatalf("a newer react did not apply exactly once (live = %d)", live())
	}
	// An older withdrawal does not undo it either.
	if apply("alice", 20, false) || live() != 1 {
		t.Fatalf("an older unreact withdrew a newer reaction (live = %d)", live())
	}

	// A withdrawal seen before its reaction is remembered: the older react
	// that arrives afterwards stays withdrawn.
	if apply("bob", 50, false) || apply("bob", 40, true) || live() != 1 {
		t.Fatalf("a react older than a recorded withdrawal took effect (live = %d)", live())
	}
	// React and unreact stamped with the same millisecond: withdrawn wins,
	// whichever order they arrive in.
	apply("carol", 60, true)
	apply("carol", 60, false)
	apply("dave", 60, false)
	apply("dave", 60, true)
	if live() != 1 {
		t.Fatalf("same-millisecond react/unreact left %d live, want only alice's", live())
	}
}

// Withdrawn rows are bounded too: at the row bound the oldest tombstone
// makes room, and a message full of live reactions takes no more.
func TestReactionsRowBound(t *testing.T) {
	s, ctx := reactionStore(t)
	rows := func() (n int) {
		t.Helper()
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM reactions`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// maxReactionRows react/unreact pairs from distinct nicks: all tombstones.
	for i := 0; i < maxReactionRows+20; i++ {
		nick := "n" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		s.SetReaction(ctx, "libera", "#go", "m1", nick, "👍", time.UnixMilli(int64(2*i)), true)
		s.SetReaction(ctx, "libera", "#go", "m1", nick, "👍", time.UnixMilli(int64(2*i+1)), false)
	}
	if n := rows(); n != maxReactionRows {
		t.Fatalf("rows = %d, want the bound %d", n, maxReactionRows)
	}
	// There is still room for a live one (a tombstone is evicted for it).
	if changed, err := s.SetReaction(ctx, "libera", "#go", "m1", "late", "👍", time.UnixMilli(9999), true); err != nil || !changed {
		t.Fatalf("a new reaction on a message full of tombstones: changed=%v err=%v", changed, err)
	}
	// An over-long sender is refused outright.
	if changed, _ := s.SetReaction(ctx, "libera", "#go", "m2", strings.Repeat("x", maxReactionSenderBytes+1), "👍", time.UnixMilli(1), true); changed {
		t.Fatal("an over-long sender was accepted")
	}
	// At the row bound an event OLDER than every recorded withdrawal is
	// dropped: replayed history must not evict the record of a more recent
	// withdrawal (which is what keeps that reaction from being resurrected).
	before := rows()
	if changed, err := s.SetReaction(ctx, "libera", "#go", "m1", "ancient", "👍", time.UnixMilli(-5), true); err != nil || changed {
		t.Fatalf("an event older than every tombstone at the row bound: changed=%v err=%v, want it dropped", changed, err)
	}
	if n := rows(); n != before {
		t.Fatalf("rows = %d after the dropped event, want %d untouched", n, before)
	}
}

// A withdrawn reaction coming back is a new live reaction: the live bound
// applies to it as to a first-time one, or tombstones would be a way round.
func TestReactionsLiveBoundOnRestore(t *testing.T) {
	s, ctx := reactionStore(t)
	nick := func(i int) string { return "n" + string(rune('a'+i%26)) + string(rune('a'+i/26)) }
	// One reaction given and withdrawn, then the message fills up with live ones.
	s.SetReaction(ctx, "libera", "#go", "m1", "early", "👍", time.UnixMilli(1), true)
	s.SetReaction(ctx, "libera", "#go", "m1", "early", "👍", time.UnixMilli(2), false)
	for i := 0; i < maxReactionsPerMessage; i++ {
		if changed, err := s.SetReaction(ctx, "libera", "#go", "m1", nick(i), "👍", time.UnixMilli(int64(10+i)), true); err != nil || !changed {
			t.Fatalf("filling: reaction %d changed=%v err=%v", i, changed, err)
		}
	}
	if changed, err := s.SetReaction(ctx, "libera", "#go", "m1", "early", "👍", time.UnixMilli(5000), true); err != nil || changed {
		t.Fatalf("restoring a withdrawn reaction at the live bound: changed=%v err=%v, want refused", changed, err)
	}
	got, err := s.ReactionsFor(ctx, "libera", "#go", []string{"m1"})
	if err != nil {
		t.Fatal(err)
	}
	live := 0
	for _, r := range got["m1"] {
		live += len(r.Senders)
	}
	if live != maxReactionsPerMessage {
		t.Fatalf("live reactions = %d, want the bound %d", live, maxReactionsPerMessage)
	}
	// With room again, the restore goes through.
	s.SetReaction(ctx, "libera", "#go", "m1", nick(0), "👍", time.UnixMilli(6000), false)
	if changed, err := s.SetReaction(ctx, "libera", "#go", "m1", "early", "👍", time.UnixMilli(7000), true); err != nil || !changed {
		t.Fatalf("restoring with room: changed=%v err=%v", changed, err)
	}
}

// WHO reacted is the nick under the network's casemapping, not its
// spelling. After a case-only nick change the same person withdraws the
// same reaction (it does not stay behind under the old spelling), and
// giving it again does not count them twice. The spelling shown is the
// latest.
func TestReactionsSenderIdentityIsCasemapped(t *testing.T) {
	s, ctx := reactionStore(t)
	fold := strings.ToLower
	set := func(nick string, ms int64, add bool) bool {
		t.Helper()
		changed, err := s.SetReactionFolded(ctx, "libera", "#go", "m1", nick, "👍", time.UnixMilli(ms), add, fold)
		if err != nil {
			t.Fatal(err)
		}
		return changed
	}
	senders := func() []string {
		t.Helper()
		got, err := s.ReactionsFor(ctx, "libera", "#go", []string{"m1"})
		if err != nil {
			t.Fatal(err)
		}
		if len(got["m1"]) == 0 {
			return nil
		}
		return got["m1"][0].Senders
	}
	if !set("Alice", 10, true) {
		t.Fatal("first reaction not recorded")
	}
	// Given again under the new spelling: still one person; shown as now spelled.
	if set("alice", 20, true) {
		t.Fatal("the same person's reaction under a new spelling was announced as a change")
	}
	if got := senders(); len(got) != 1 || got[0] != "alice" {
		t.Fatalf("senders = %v, want the one person, as last spelled", got)
	}
	// Withdrawn under yet another spelling: it is gone, not left behind.
	if !set("ALICE", 30, false) {
		t.Fatal("the withdrawal did not change anything")
	}
	if got := senders(); len(got) != 0 {
		t.Fatalf("senders after the withdrawal = %v, want none", got)
	}
	// Someone else is someone else.
	set("bob", 40, true)
	set("Alice", 50, true)
	if got := senders(); len(got) != 2 {
		t.Fatalf("senders = %v, want bob and Alice", got)
	}
}

// A lookup finds reactions whatever characters a msgid holds, and however
// many msgids are asked for at once.
func TestReactionsForAnyMsgID(t *testing.T) {
	s, ctx := reactionStore(t)
	odd := []string{`quote"d`, `back\slash`, "sp ace", "ünï-cödé", "a,b", "<&>", "'); DROP TABLE reactions; --"}
	var ask []string
	for i, id := range odd {
		if _, err := s.Append(ctx, "libera", "#go", Message{
			Time: time.UnixMilli(int64(10000 + i)), MsgID: id, Sender: "bob", Command: "PRIVMSG", Raw: ":bob!u@h PRIVMSG #go :x",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetReaction(ctx, "libera", "#go", id, "alice", "👍", time.UnixMilli(int64(20000+i)), true); err != nil {
			t.Fatal(err)
		}
		ask = append(ask, id)
	}
	ask = append(ask, "m1", "no-such-message")
	got, err := s.ReactionsFor(ctx, "libera", "#go", ask)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(odd) {
		t.Fatalf("reactions found for %d messages, want %d: %v", len(got), len(odd), got)
	}
	for _, id := range odd {
		if r := got[id]; len(r) != 1 || r[0].Reaction != "👍" || len(r[0].Senders) != 1 || r[0].Senders[0] != "alice" {
			t.Errorf("msgid %q: reactions %v", id, r)
		}
	}
	// One msgid, and none.
	if got, err = s.ReactionsFor(ctx, "libera", "#go", odd[:1]); err != nil || len(got) != 1 {
		t.Errorf("one msgid: %v, %v", got, err)
	}
	if got, err = s.ReactionsFor(ctx, "libera", "#go", nil); err != nil || got != nil {
		t.Errorf("no msgids: %v, %v", got, err)
	}
}
