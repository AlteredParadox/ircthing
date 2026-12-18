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
	"database/sql"
	"encoding/json"
	"errors"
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
	// maxReactionsPerMessage bounds the LIVE reactions one message can show,
	// and maxReactionRows the rows it can hold including withdrawn ones, so
	// neither a flood of distinct reactions nor one of react/unreact pairs
	// can grow a single message without limit. At the row bound the oldest
	// tombstone makes room.
	maxReactionsPerMessage = 64
	maxReactionRows        = 128
	// maxReactionSenderBytes bounds the reacting nick. Real NICKLEN is a
	// few dozen bytes; a history page carries every sender of every
	// reaction, so this is part of what keeps that page bounded.
	maxReactionSenderBytes = 128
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

// SetReaction applies one react (add) or unreact event, stamped at, to the
// message with the given msgid in a buffer, and reports whether what clients
// SEE changed — so the caller only announces real changes.
//
// Events are ordered by their own time, not by arrival: the newest one for
// a (message, sender, reaction) wins, and on a tie the withdrawal does. An
// event older than what is recorded is ignored, which is what keeps a
// reaction withdrawn live from being resurrected by an older "react" that
// arrives afterwards in replayed or fetched history. For that a withdrawal
// is recorded even when no reaction was known (a tombstone).
//
// Nothing changes, and false is returned, for: an invalid reaction or an
// over-long sender, a message the buffer does not hold, an event older than
// the recorded one, a reaction (new, or restored after a withdrawal) on a
// message already at its bound of live reactions, or a first-seen event on
// a message at its row bound that is older than every withdrawal recorded.
func (s *Store) SetReaction(ctx context.Context, network, target, msgid, sender, reaction string, at time.Time, add bool) (bool, error) {
	return s.SetReactionFolded(ctx, network, target, msgid, sender, reaction, at, add, nil)
}

// SetReactionFolded is SetReaction with the network's casemapping: WHO
// reacted is the nick folded by fold (nil: as spelled), so that a reaction
// given as "Alice" is the one withdrawn, or given again, by "alice" — a
// case-only nick change does not make a second person. The spelling last
// used is kept beside it, for display.
func (s *Store) SetReactionFolded(ctx context.Context, network, target, msgid, nick, reaction string, at time.Time, add bool, fold func(string) string) (bool, error) {
	sender := nick
	if fold != nil {
		sender = fold(nick)
	}
	nick = strings.Clone(nick)
	if msgid == "" || sender == "" || len(sender) > maxReactionSenderBytes || !ValidReaction(reaction) {
		return false, nil
	}
	msgid = clampUTF8(msgid, maxStoredFieldBytes) // as append stored it
	sender, reaction = strings.Clone(sender), strings.Clone(reaction)
	ts := at.UnixMilli()
	removed := 0
	if !add {
		removed = 1
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	bufID, err := s.bufferID(ctx, network, target, false)
	if err != nil || bufID == 0 {
		return false, err
	}
	var prevTS int64
	var prevRemoved int
	err = s.db.QueryRowContext(ctx,
		`SELECT ts, removed FROM reactions WHERE buffer_id = ? AND msgid = ? AND sender = ? AND reaction = ?`,
		bufID, msgid, sender, reaction).Scan(&prevTS, &prevRemoved)
	switch {
	case err == nil:
		// Known pair: the newer event wins; on a tie the withdrawal does.
		if ts < prevTS || (ts == prevTS && add) {
			return false, nil
		}
		if add && prevRemoved == 1 {
			// Withdrawn -> live is a new live reaction like any other: the
			// live bound applies, or tombstones would be a way around it.
			var live int
			if err := s.db.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM reactions WHERE buffer_id = ? AND msgid = ? AND removed = 0`,
				bufID, msgid).Scan(&live); err != nil {
				return false, err
			}
			if live >= maxReactionsPerMessage {
				return false, nil
			}
		}
		if _, err := s.db.ExecContext(ctx,
			`UPDATE reactions SET ts = ?, removed = ?, nick = ? WHERE buffer_id = ? AND msgid = ? AND sender = ? AND reaction = ?`,
			ts, removed, nick, bufID, msgid, sender, reaction); err != nil {
			return false, err
		}
		return (prevRemoved == 1) == add, nil // visible only if live <-> withdrawn flipped
	case !errors.Is(err, sql.ErrNoRows):
		return false, err
	}

	// A pair not seen before. The parent must be stored here, and the
	// message must have room (a new live reaction under the live bound; any
	// new row under the row bound, evicting the oldest tombstone if needed).
	var parent, live, rows int
	if err := s.db.QueryRowContext(ctx, `
		SELECT (SELECT COUNT(*) FROM messages WHERE buffer_id = ?1 AND msgid = ?2),
		       (SELECT COUNT(*) FROM reactions WHERE buffer_id = ?1 AND msgid = ?2 AND removed = 0),
		       (SELECT COUNT(*) FROM reactions WHERE buffer_id = ?1 AND msgid = ?2)`,
		bufID, msgid).Scan(&parent, &live, &rows); err != nil {
		return false, err
	}
	if parent == 0 || (add && live >= maxReactionsPerMessage) {
		return false, nil
	}
	if rows >= maxReactionRows {
		res, err := s.db.ExecContext(ctx, `
			DELETE FROM reactions WHERE (buffer_id, msgid, sender, reaction) IN (
				SELECT buffer_id, msgid, sender, reaction FROM reactions
				WHERE buffer_id = ? AND msgid = ? AND removed = 1 AND ts <= ? ORDER BY ts LIMIT 1)`, bufID, msgid, ts)
		if err != nil {
			return false, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			// All live, or every tombstone is NEWER than this event: an old
			// event (replayed history) must not push out the record of a
			// more recent withdrawal. The row bound holds and it is dropped.
			return false, nil
		}
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO reactions (buffer_id, msgid, sender, nick, reaction, ts, removed) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		bufID, msgid, sender, nick, reaction, ts, removed); err != nil {
		return false, err
	}
	return add, nil // a first-seen withdrawal is recorded but shows nothing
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
	// The msgids go in as ONE parameter, a JSON array that json_each turns
	// back into rows, so the statement is the same text however many there
	// are. (A msgid that is not valid UTF-8 does not survive the encoding
	// and finds nothing. No server sends one, and it would not survive the
	// trip to the browser either.)
	ids, err := json.Marshal(msgids)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT msgid, reaction, CASE WHEN nick = '' THEN sender ELSE nick END FROM reactions
		 WHERE buffer_id = ? AND removed = 0 AND msgid IN (SELECT value FROM json_each(?))
		 ORDER BY ts, sender, reaction`, bufID, string(ids))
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
		out[msgid] = addSender(out[msgid], reaction, sender)
	}
	return out, rows.Err()
}

// addSender records that sender gave reaction: under the reaction's entry
// in list if it has one, in a new entry at the end if not.
func addSender(list []Reaction, reaction, sender string) []Reaction {
	for i := range list {
		if list[i].Reaction == reaction {
			list[i].Senders = append(list[i].Senders, sender)
			return list
		}
	}
	return append(list, Reaction{Reaction: reaction, Senders: []string{sender}})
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
