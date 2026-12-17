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
	"errors"
	"fmt"
)

// renameMergeMaxRows bounds the rows a rename may move between two buffers
// (the smaller of the two — see RenameBuffer). The move is one transaction
// under s.mu; it touches two indexes per row and no FTS data (the FTS
// triggers fire on INSERT and DELETE only), so this many rows is well under
// a second. Above it the two histories are left as they are.
var renameMergeMaxRows = 50000 // a variable so tests can lower it

// ErrRenameTooLarge reports a rename that would have to merge two buffers
// which both hold more than renameMergeMaxRows messages.
var ErrRenameTooLarge = errors.New("store: both buffers are too large to merge")

// RenameBuffer gives the stored buffer `from` the name `to` — a channel
// rename (draft/channel-rename): the history, read marker and reactions
// stay with the conversation instead of being split across two names.
// Both names are resolved under fold. It reports whether a stored buffer
// was renamed; false means there was nothing stored under `from`.
//
// If no other buffer holds `to` (or `to` is the same buffer in another
// casing) the row is simply renamed. If a DIFFERENT buffer already holds
// it — the user was in a channel of that name before — the two become one
// buffer named `to`: each message once (when both hold a msgid, a redacted
// copy is the one kept, so a merge never brings deleted text back),
// reactions from both, the newer read marker.
//
// The merge is ONE transaction, with the cache eviction under the same
// lock acquisition: there is no half-merged state to be interrupted in, and
// no moment at which a reader sees cached rows for a buffer whose row is
// gone. To keep that transaction short it always moves the SMALLER buffer
// into the larger one and renames the survivor, so the cost is bounded by
// the smaller side — which also means a server cannot make each rename of
// a large channel cost its whole history by first creating a small buffer
// under the new name. Only when both sides exceed renameMergeMaxRows is the
// merge refused (ErrRenameTooLarge) and nothing changed.
func (s *Store) RenameBuffer(ctx context.Context, network, from, to string, fold func(string) string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fromName, fromID, err := s.resolveBufferLocked(ctx, network, from, fold)
	if err != nil || fromID == 0 {
		return false, err
	}
	toName, toID, err := s.resolveBufferLocked(ctx, network, to, fold)
	if err != nil {
		return false, err
	}
	if toID == 0 || toID == fromID {
		if _, err := s.db.ExecContext(ctx, `UPDATE buffers SET name = ? WHERE id = ?`, to, fromID); err != nil {
			return false, err
		}
		delete(s.buffers, bufKey{network: network, target: fromName})
		s.buffers[bufKey{network: network, target: to}] = fromID
		// The hot ring's rows carry the buffer name they were cached
		// under; drop it so nothing is served labelled with the old one.
		s.dropRingLocked(fromID)
		return true, nil
	}

	survivor, err := s.mergeBuffersLocked(ctx, fromID, toID, to)
	if err != nil {
		return false, err
	}
	s.dropRingLocked(fromID)
	s.dropRingLocked(toID)
	delete(s.buffers, bufKey{network: network, target: fromName})
	delete(s.buffers, bufKey{network: network, target: toName})
	s.buffers[bufKey{network: network, target: to}] = survivor
	return true, nil
}

// mergeBuffersLocked folds the buffers a and b into one named name, in a
// single transaction, and returns the id of the row that survives (the one
// that held more messages; the other's rows move into it). Caller holds
// s.mu and evicts the caches.
func (s *Store) mergeBuffersLocked(ctx context.Context, a, b int64, name string) (int64, error) {
	// Sizes are counted only as far as they matter — up to one past the
	// cap — so deciding costs no more than the merge is allowed to: a
	// rename involving a huge history, merged or refused, never scans it.
	var na, nb int
	if err := s.db.QueryRowContext(ctx, `
		SELECT (SELECT COUNT(*) FROM (SELECT 1 FROM messages WHERE buffer_id = ?1 LIMIT ?3)),
		       (SELECT COUNT(*) FROM (SELECT 1 FROM messages WHERE buffer_id = ?2 LIMIT ?3))`,
		a, b, renameMergeMaxRows+1).Scan(&na, &nb); err != nil {
		return 0, err
	}
	// A side counted past the cap is "large", whatever its true size; the
	// other, if within the cap, is exactly counted and is the one to move.
	big, small, moved := a, b, nb
	if nb > na {
		big, small, moved = b, a, na
	}
	if moved > renameMergeMaxRows {
		return 0, fmt.Errorf("%w (both hold more than %d messages)", ErrRenameTooLarge, renameMergeMaxRows)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	for _, q := range []string{
		// A msgid both hold is kept once. If the copy about to be dropped is
		// the redacted one, drop the OTHER instead: a redaction scrubbed that
		// text for good and the merge must not bring it back.
		`DELETE FROM messages WHERE buffer_id = ?1 AND redacted = 0 AND msgid IN (
			SELECT msgid FROM messages WHERE buffer_id = ?2 AND redacted = 1 AND msgid IS NOT NULL)`,
		`DELETE FROM messages WHERE buffer_id = ?2 AND msgid IS NOT NULL AND EXISTS (
			SELECT 1 FROM messages t WHERE t.buffer_id = ?1 AND t.msgid = messages.msgid)`,
		`UPDATE messages SET buffer_id = ?1 WHERE buffer_id = ?2`,
		// Reactions and their tombstones follow. Where both sides hold the
		// same (message, sender, reaction), the NEWER event stands and a
		// withdrawal wins a tie — SetReaction's rule, so which buffer happens
		// to survive cannot bring a withdrawn reaction back or lose a later
		// one. (A message both held can come out with up to twice the usual
		// bound of reaction rows; SetReaction holds the line from there.)
		`INSERT INTO reactions (buffer_id, msgid, sender, nick, reaction, ts, removed)
		 SELECT ?1, msgid, sender, nick, reaction, ts, removed FROM reactions WHERE buffer_id = ?2
		 ON CONFLICT (buffer_id, msgid, sender, reaction) DO UPDATE
		 SET ts = excluded.ts, removed = excluded.removed, nick = excluded.nick
		 WHERE excluded.ts > reactions.ts OR (excluded.ts = reactions.ts AND excluded.removed = 1)`,
		`INSERT INTO read_markers (buffer_id, ts) SELECT ?1, ts FROM read_markers WHERE buffer_id = ?2
		 ON CONFLICT (buffer_id) DO UPDATE SET ts = MAX(ts, excluded.ts)`,
		// Hidden only if both were: a live conversation resurfaces the pair.
		`UPDATE buffers SET archived = MIN(archived, (SELECT archived FROM buffers WHERE id = ?2)) WHERE id = ?1`,
		`DELETE FROM buffers WHERE id = ?2`,
	} {
		if _, err := tx.ExecContext(ctx, q, big, small); err != nil {
			return 0, err
		}
	}
	// The other row is gone, so the name is free for the survivor.
	if _, err := tx.ExecContext(ctx, `UPDATE buffers SET name = ? WHERE id = ?`, name, big); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return big, nil
}
