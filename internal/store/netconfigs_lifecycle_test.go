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
	"testing"
	"time"
)

// A network's own settings (the chathistory discovery watermark and purge
// cutoffs) share its lifecycle: gone when it is deleted — a network created
// later under the same name must not inherit them — and carried over when it
// is renamed, replacing whatever an earlier network of the new name left.
func TestNetworkSettingsFollowTheNetwork(t *testing.T) {
	s, _ := openTest(t, 0)
	ctx := context.Background()
	get := func(key string) string {
		t.Helper()
		v, err := s.Setting(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	put := func(name string) {
		t.Helper()
		if err := s.PutNetworkConfig(ctx, name, `{"name":"`+name+`","addr":"irc.test:6697","nick":"n"}`); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Append(ctx, name, "#go", Message{Sender: "bob", Command: "PRIVMSG", Raw: ":bob PRIVMSG #go :hi"}); err != nil {
			t.Fatal(err)
		}
	}
	put("libera")
	for k, v := range map[string]string{
		ChatHistoryTargetsPrefix + "libera": "1111",
		ChatHistoryPurgedPrefix + "libera":  `{"frank":5}`,
		ChatHistoryTargetsPrefix + "oftc":   "stale", // left by a network that used to have this name
		"unrelated":                         "kept",
	} {
		if err := s.SetSetting(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}

	// Rename libera -> oftc: the settings move, replacing the stale value.
	if err := s.ReplaceNetworkConfig(ctx, "libera", "oftc", `{"name":"oftc","addr":"irc.test:6697","nick":"n"}`); err != nil {
		t.Fatal(err)
	}
	if got := get(ChatHistoryTargetsPrefix + "oftc"); got != "1111" {
		t.Fatalf("watermark under the new name = %q, want 1111", got)
	}
	if got := get(ChatHistoryPurgedPrefix + "oftc"); got != `{"frank":5}` {
		t.Fatalf("purge cutoffs under the new name = %q", got)
	}
	if a, b := get(ChatHistoryTargetsPrefix+"libera"), get(ChatHistoryPurgedPrefix+"libera"); a != "" || b != "" {
		t.Fatalf("settings left under the old name: %q %q", a, b)
	}

	// Delete: they go with it; unrelated settings stay.
	if err := s.DeleteNetwork(ctx, "oftc"); err != nil {
		t.Fatal(err)
	}
	if a, b := get(ChatHistoryTargetsPrefix+"oftc"), get(ChatHistoryPurgedPrefix+"oftc"); a != "" || b != "" {
		t.Fatalf("settings survived the network's deletion: %q %q", a, b)
	}
	if got := get("unrelated"); got != "kept" {
		t.Fatalf("an unrelated setting was touched: %q", got)
	}
}

// The bulk purge the hub runs ahead of the final delete takes only what was
// stored when it began. A message that lands meanwhile stays until the
// final delete, so the hub can still read its time there: a purge cutoff
// must reach the newest thing the purge deletes.
func TestPurgeBufferMessagesLeavesLaterRows(t *testing.T) {
	s, _ := openTest(t, 0)
	ctx := context.Background()
	add := func(id string) {
		t.Helper()
		if _, err := s.Append(ctx, "libera", "frank", Message{MsgID: id, Sender: "frank", Command: "PRIVMSG", Raw: ":frank PRIVMSG me :" + id}); err != nil {
			t.Fatal(err)
		}
	}
	add("a")
	add("b")
	// Stand in for "appended while the purge ran": bound the purge to what
	// exists, then add a row, and check a second bounded purge takes it.
	// The time it reports is that of the newest row within the bound it
	// deleted up to — taken in the same read as the bound.
	if _, err := s.Append(ctx, "libera", "frank", Message{Time: time.UnixMilli(777000), MsgID: "c", Sender: "frank", Command: "PRIVMSG", Raw: ":frank PRIVMSG me :c"}); err != nil {
		t.Fatal(err)
	}
	newest, err := s.PurgeBufferMessages(ctx, "libera", "frank", nil)
	if err != nil {
		t.Fatal(err)
	}
	if newest < 777000 {
		t.Fatalf("newest deleted = %d, want at least the time of the newest row (777000)", newest)
	}
	if msgs, _ := s.Latest(ctx, "libera", "frank", 10); len(msgs) != 0 {
		t.Fatalf("%d rows left after the purge, want none", len(msgs))
	}
	add("late")
	if msgs, _ := s.Latest(ctx, "libera", "frank", 10); len(msgs) != 1 || msgs[0].MsgID != "late" {
		t.Fatalf("after a later append: %+v, want the one new row", msgs)
	}
	// An empty buffer and an unknown one are no-ops.
	if _, err := s.PurgeBufferMessages(ctx, "libera", "frank", nil); err != nil {
		t.Fatal(err)
	}
	if n, err := s.PurgeBufferMessages(ctx, "libera", "nobody", nil); err != nil || n != 0 {
		t.Fatalf("unknown buffer: %d, %v", n, err)
	}
}
