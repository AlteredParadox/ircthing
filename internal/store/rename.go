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
	"time"
)

// renameMergeChunk bounds how many rows one step of a rename-merge moves
// while holding s.mu. Moving a row touches two indexes but no FTS data (the
// FTS triggers fire on INSERT and DELETE only), so it is much cheaper than a
// delete and the chunk can be larger than pruneChunk.
const renameMergeChunk = 2000

// RenameBuffer gives the stored buffer `from` the name `to` — a channel
// rename (draft/channel-rename): the history, read marker and reactions
// stay with the conversation instead of being split across two names.
// Both names are resolved under fold. It reports whether a stored buffer
// was renamed; false means there was nothing stored under `from`.
//
// If no other buffer holds `to` (or `to` is the same buffer in another
// casing) the row is simply renamed. If a DIFFERENT buffer already holds
// it — the user was in a channel of that name before — the two are merged
// into that one: messages move across (a message both already hold, by
// msgid, is kept once), reactions follow, the newer read marker wins, and
// the `from` row is removed. The merge runs in bounded chunks with the lock
// released between them, like a purge, so it cannot stall other buffers.
func (s *Store) RenameBuffer(ctx context.Context, network, from, to string, fold func(string) string) (bool, error) {
	s.mu.Lock()
	fromName, fromID, err := s.resolveBufferLocked(ctx, network, from, fold)
	if err != nil || fromID == 0 {
		s.mu.Unlock()
		return false, err
	}
	_, toID, err := s.resolveBufferLocked(ctx, network, to, fold)
	if err != nil {
		s.mu.Unlock()
		return false, err
	}
	if toID == 0 || toID == fromID {
		_, err := s.db.ExecContext(ctx, `UPDATE buffers SET name = ? WHERE id = ?`, to, fromID)
		if err == nil {
			delete(s.buffers, bufKey{network: network, target: fromName})
			s.buffers[bufKey{network: network, target: to}] = fromID
			// The hot ring's rows carry the buffer name they were cached
			// under; drop it so nothing is served labelled with the old one.
			s.dropRingLocked(fromID)
		}
		s.mu.Unlock()
		return err == nil, err
	}
	s.mu.Unlock()

	if err := s.mergeBufferRows(ctx, fromID, toID); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropRingLocked(fromID)
	s.dropRingLocked(toID)
	delete(s.buffers, bufKey{network: network, target: fromName})
	return true, nil
}

// mergeBufferRows moves everything buffer fromID holds into buffer toID and
// removes the fromID row: messages (in bounded chunks, s.mu released
// between them), then reactions, the read marker and the row itself in one
// transaction. Caller must NOT hold s.mu.
func (s *Store) mergeBufferRows(ctx context.Context, fromID, toID int64) error {
	// First drop from `from` what `to` already holds (the unique
	// (buffer, msgid) index would refuse those moves), then move the rest.
	if _, err := s.deleteChunked(ctx, nil,
		`DELETE FROM messages WHERE id IN (
			SELECT m.id FROM messages m
			WHERE m.buffer_id = ?1 AND m.msgid IS NOT NULL
			  AND EXISTS (SELECT 1 FROM messages t WHERE t.buffer_id = ?2 AND t.msgid = m.msgid)
			LIMIT ?3)`, fromID, toID); err != nil {
		return err
	}
	for {
		s.mu.Lock()
		res, err := s.db.ExecContext(ctx,
			`UPDATE messages SET buffer_id = ?1 WHERE id IN (SELECT id FROM messages WHERE buffer_id = ?2 LIMIT ?3)`,
			toID, fromID, renameMergeChunk)
		s.mu.Unlock()
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n < renameMergeChunk {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pruneChunkPause):
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`INSERT OR IGNORE INTO reactions (buffer_id, msgid, sender, reaction, ts)
		 SELECT ?1, msgid, sender, reaction, ts FROM reactions WHERE buffer_id = ?2`,
		`INSERT INTO read_markers (buffer_id, ts) SELECT ?1, ts FROM read_markers WHERE buffer_id = ?2
		 ON CONFLICT (buffer_id) DO UPDATE SET ts = MAX(ts, excluded.ts)`,
		// A live conversation moving in resurfaces an archived target.
		`UPDATE buffers SET archived = 0 WHERE id = ?1 AND (SELECT archived FROM buffers WHERE id = ?2) = 0`,
		// Cascades anything appended to `from` since the last chunk.
		`DELETE FROM buffers WHERE id = ?2`,
	} {
		if _, err := tx.ExecContext(ctx, q, toID, fromID); err != nil {
			return err
		}
	}
	return tx.Commit()
}
