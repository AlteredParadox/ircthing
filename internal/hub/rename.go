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
	"log"
	"strings"
	"unicode/utf8"

	"ircthing/internal/irc"
	"ircthing/internal/netconf"

	ircv4 "gopkg.in/irc.v4"
)

// Channel renames (draft/channel-rename,
// https://ircv3.net/specs/extensions/channel-rename, work in progress,
// fetched 2026-12-17): ":nick!user@host RENAME <old> <new> :<reason>" tells
// us a channel we are in changed its name, "without closing it down and
// redirecting to a new one … and avoids issues with client-side logging
// where history is split across multiple channel names". So the stored
// buffer follows the channel: history, read marker and reactions stay with
// the conversation (store.RenameBuffer), the stored autojoin list swaps the
// names, and clients are told to re-key.

// BufferRenamedData is the "buffer_renamed" push: the buffer From of a
// network is now To. Clients drop what they hold under From and, if it was
// showing, switch to To.
type BufferRenamedData struct {
	Network string `json:"network"`
	From    string `json:"from"`
	To      string `json:"to"`
}

// validRename reports whether a RENAME names two channels we can file
// under: channel names per CHANTYPES, storable, and free of the bytes that
// would poison the stored config (see persistAutojoin).
func validRename(c Conn, from, to string) bool {
	for _, ch := range []string{from, to} {
		if ch == "" || len(ch) > maxPersistedChannelLen || !c.IsChannel(ch) ||
			strings.ContainsAny(ch, " ,\r\n\x00") || !utf8.ValidString(ch) {
			return false
		}
	}
	return true
}

// applyRename handles a live RENAME: it renames (or merges) the stored
// buffer, records the rename as a line of the channel's scrollback, tells
// clients, and swaps the names in the stored autojoin list.
func (h *Hub) applyRename(ctx context.Context, c Conn, ev irc.Event) {
	from, to := ev.Msg.Param(0), ev.Msg.Param(1)
	if !validRename(c, from, to) {
		return
	}
	// One observable mutation, like persistEvent: serialized with
	// close_buffer so a client never sees the rename interleaved with one.
	h.bufferMutationMu.Lock()
	oldName := h.store.CanonicalBuffer(ctx, ev.Network, from, c.Fold)
	renamed, err := h.store.RenameBuffer(ctx, ev.Network, from, to, c.Fold)
	if err != nil {
		h.bufferMutationMu.Unlock()
		h.errLog.persist.printf("irc[%s]: rename buffer %q to %q: %v", ev.Network, from, to, err)
		return
	}
	stored, err := h.store.AppendFolded(ctx, ev.Network, to, c.Fold, storeMessage(ev))
	if err != nil {
		h.errLog.persist.printf("irc[%s]: persist RENAME to %q: %v", ev.Network, to, err)
	}
	newName := h.store.CanonicalBuffer(ctx, ev.Network, to, c.Fold)
	if renamed && oldName != newName {
		h.broadcast(envelope("buffer_renamed", 0, BufferRenamedData{Network: ev.Network, From: oldName, To: newName}))
	}
	if err == nil && stored.ID != 0 {
		h.broadcast(envelope("event", 0, eventData(stored)))
	}
	h.bufferMutationMu.Unlock()

	h.renameAutojoin(ctx, c, ev.Network, []string{from}, to)
}

// renameAutojoin drops channels from the stored autojoin list and, when
// `to` is given, adds that one — a restart must rejoin the channel under
// the name it has now. Best-effort and TryLock for the reasons spelled out
// in persistAutojoin.
func (h *Hub) renameAutojoin(ctx context.Context, c Conn, network string, drop []string, to string) {
	if !h.netOps.TryLock() {
		return
	}
	defer h.netOps.Unlock()
	if err := h.updateAutojoinLocked(ctx, network, drop, nil, false, c.Fold); err != nil {
		log.Printf("irc[%s]: persist autojoin RENAME (drop): %v", network, err)
		return
	}
	if to == "" {
		return
	}
	var keys map[string]string
	if key := c.ChannelKey(to); key != "" && netconf.ValidChannelKey(key) {
		keys = map[string]string{to: key}
	}
	if err := h.updateAutojoinLocked(ctx, network, []string{to}, keys, true, c.Fold); err != nil {
		log.Printf("irc[%s]: persist autojoin RENAME (add): %v", network, err)
	}
}

// followRename handles "FAIL JOIN CHANNEL_RENAMED <old> <new> :…": the
// channel we tried to join has a new name ("server implementations MAY keep
// track of renames and send a FAIL JOIN CHANNEL_RENAMED message to clients
// attempting to join the old channel name"). Join the new name, as the
// spec's example does, and stop asking for the old one at every restart.
// One JOIN per FAIL the server sends, so it cannot be turned into a loop of
// our own making; a channel we are already in is left alone.
func (h *Hub) followRename(ctx context.Context, c Conn, ev irc.Event) {
	from, to := ev.Msg.Param(2), ev.Msg.Param(3)
	if len(ev.Msg.Params) < 5 || !validRename(c, from, to) || c.Fold(from) == c.Fold(to) {
		return
	}
	h.renameAutojoin(ctx, c, ev.Network, []string{from}, "")
	if _, _, joined := c.Channel(to); joined {
		return
	}
	params := []string{to}
	if key := c.ChannelKey(from); key != "" && netconf.ValidChannelKey(key) {
		params = append(params, key)
	}
	_ = c.Send(&ircv4.Message{Command: "JOIN", Params: params})
}
