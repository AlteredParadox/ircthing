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
	"errors"
	"time"
)

// MessageByMsgID finds a message by its msgid anywhere on a network: which
// buffer holds it, and the row. A msgid is unique per buffer, not per
// network, so in principle more than one buffer could hold it; the first
// found is returned. For the two callers that need "where did this message
// end up" — a redaction of a message that was filed somewhere other than
// its wire target, and a replayed line that must rejoin the copy stored
// when it arrived live.
//
// The lookup probes the per-buffer unique (buffer_id, msgid) index once per
// buffer of the network, so it costs a few thousand index probes at the
// buffer cap, not a scan of the messages.
func (s *Store) MessageByMsgID(ctx context.Context, network, msgid string) (Message, bool, error) {
	if msgid == "" {
		return Message{}, false, nil
	}
	msgid = clampUTF8(msgid, maxStoredFieldBytes) // as append stored it
	s.mu.Lock()
	defer s.mu.Unlock()

	netID, err := s.networkID(ctx, network, false)
	if err != nil || netID == 0 {
		return Message{}, false, err
	}
	var (
		m        Message
		ts       int64
		id       sql.NullString
		redacted int
		reason   sql.NullString
	)
	err = s.db.QueryRowContext(ctx, `
		SELECT b.name, m.id, m.ts, m.msgid, m.sender, m.command, m.raw, m.redacted, m.redact_reason
		FROM buffers b JOIN messages m ON m.buffer_id = b.id AND m.msgid = ?2
		WHERE b.network_id = ?1
		LIMIT 1`, netID, msgid).Scan(&m.Target, &m.ID, &ts, &id, &m.Sender, &m.Command, &m.Raw, &redacted, &reason)
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, false, nil
	}
	if err != nil {
		return Message{}, false, err
	}
	m.Network = network
	m.Time = time.UnixMilli(ts)
	m.MsgID = id.String
	m.Redacted = redacted != 0
	m.RedactReason = reason.String
	return m, true, nil
}
