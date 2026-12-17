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
	"strings"
	"time"
	"unicode/utf8"
)

// Reactions (+draft/react / +draft/unreact,
// https://ircv3.net/specs/client-tags/react, fetched 2026-12-17) are state
// attached to a stored message, keyed by its msgid — see migration 0014.

// Reaction is one distinct reaction on a message and who gave it, in the
// order they did.
type Reaction struct {
	Reaction string
	Senders  []string
}

const (
	// MaxReactionBytes bounds a reaction value. The spec leaves it open
	// ("Clients might wish to apply their own restrictions … a byte limit
	// may be appropriate"); 64 bytes fits any emoji sequence and a short
	// word, and keeps a hostile value out of the table.
	MaxReactionBytes = 64
	// maxReactionsPerMessage bounds the rows one message can collect, so a
	// flood of distinct reactions cannot grow a single message without limit.
	maxReactionsPerMessage = 64
)

// ValidReaction reports whether value is acceptable as a reaction: non-empty
// after trimming, bounded, valid UTF-8, and free of control characters.
func ValidReaction(value string) bool {
	if strings.TrimSpace(value) == "" || len(value) > MaxReactionBytes || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// SetReaction adds (add) or removes sender's reaction on the message with
// the given msgid in a buffer. It reports whether anything changed, so the
// caller only announces real changes: adding a reaction that is already
// there, removing one that is not, reacting to a message the buffer does not
// hold, or exceeding the per-message bound all return false.
func (s *Store) SetReaction(ctx context.Context, network, target, msgid, sender, reaction string, at time.Time, add bool) (bool, error) {
	if msgid == "" || sender == "" || !ValidReaction(reaction) {
		return false, nil
	}
	msgid = clampUTF8(msgid, maxStoredFieldBytes) // as append stored it
	sender = strings.Clone(clampUTF8(sender, maxStoredFieldBytes))
	reaction = strings.Clone(reaction)
	s.mu.Lock()
	defer s.mu.Unlock()

	bufID, err := s.bufferID(ctx, network, target, false)
	if err != nil || bufID == 0 {
		return false, err
	}
	if !add {
		res, err := s.db.ExecContext(ctx,
			`DELETE FROM reactions WHERE buffer_id = ? AND msgid = ? AND sender = ? AND reaction = ?`,
			bufID, msgid, sender, reaction)
		if err != nil {
			return false, err
		}
		n, _ := res.RowsAffected()
		return n > 0, nil
	}
	// One statement: insert only when the parent is stored here and the
	// message is under its bound. OR IGNORE makes a repeat a no-op.
	res, err := s.db.ExecContext(ctx, `
		INSERT OR IGNORE INTO reactions (buffer_id, msgid, sender, reaction, ts)
		SELECT ?1, ?2, ?3, ?4, ?5
		WHERE EXISTS (SELECT 1 FROM messages WHERE buffer_id = ?1 AND msgid = ?2)
		  AND (SELECT COUNT(*) FROM reactions WHERE buffer_id = ?1 AND msgid = ?2) < ?6`,
		bufID, msgid, sender, reaction, at.UnixMilli(), maxReactionsPerMessage)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// maxReactionLookup bounds the msgids one ReactionsFor call resolves (a
// history page is at most 500 messages; SQLite's default variable limit is
// far above this).
const maxReactionLookup = 512

// ReactionsFor returns the reactions on the given messages of a buffer,
// keyed by msgid. Reactions on a message, and the senders of a reaction,
// are in the order they were first given.
func (s *Store) ReactionsFor(ctx context.Context, network, target string, msgids []string) (map[string][]Reaction, error) {
	if len(msgids) == 0 {
		return nil, nil
	}
	if len(msgids) > maxReactionLookup {
		msgids = msgids[:maxReactionLookup]
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	bufID, err := s.bufferID(ctx, network, target, false)
	if err != nil || bufID == 0 {
		return nil, err
	}
	args := make([]any, 0, len(msgids)+1)
	args = append(args, bufID)
	for _, id := range msgids {
		args = append(args, id)
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT msgid, reaction, sender FROM reactions
		 WHERE buffer_id = ? AND msgid IN (?`+strings.Repeat(",?", len(msgids)-1)+`)
		 ORDER BY ts, sender, reaction`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string][]Reaction)
	for rows.Next() {
		var msgid, reaction, sender string
		if err := rows.Scan(&msgid, &reaction, &sender); err != nil {
			return nil, err
		}
		list := out[msgid]
		found := false
		for i := range list {
			if list[i].Reaction == reaction {
				list[i].Senders = append(list[i].Senders, sender)
				found = true
				break
			}
		}
		if !found {
			list = append(list, Reaction{Reaction: reaction, Senders: []string{sender}})
		}
		out[msgid] = list
	}
	return out, rows.Err()
}

// pruneOrphanReactions deletes reactions whose parent message is no longer
// stored (retention pruned it), in bounded chunks like the message prune so
// s.mu is never held long. Called from the retention pass.
func (s *Store) pruneOrphanReactions(ctx context.Context) error {
	for {
		s.mu.Lock()
		res, err := s.db.ExecContext(ctx, `
			DELETE FROM reactions WHERE (buffer_id, msgid, sender, reaction) IN (
				SELECT r.buffer_id, r.msgid, r.sender, r.reaction FROM reactions r
				WHERE NOT EXISTS (SELECT 1 FROM messages m WHERE m.buffer_id = r.buffer_id AND m.msgid = r.msgid)
				LIMIT ?)`, pruneChunk)
		s.mu.Unlock()
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n < int64(pruneChunk) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pruneChunkPause):
		}
	}
}
