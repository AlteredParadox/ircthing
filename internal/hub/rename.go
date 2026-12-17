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
	"log"
	"slices"
	"strings"
	"time"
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
//
// The store work happens under bufferMutationMu — one observable mutation,
// serialized with close_buffer like persistEvent — and that is affordable
// because it is bounded: a rename onto a free name is one row update, and a
// merge is one transaction that moves the SMALLER of the two buffers, capped
// (store.RenameBuffer). A server cannot make it cost a large channel's
// history by first creating a small buffer under the new name: the small
// one is what moves.
func (h *Hub) applyRename(ctx context.Context, c Conn, ev irc.Event) {
	from, to := ev.Msg.Param(0), ev.Msg.Param(1)
	if !validRename(c, from, to) {
		return
	}
	h.bufferMutationMu.Lock()
	oldName := h.store.CanonicalBuffer(ctx, ev.Network, from, c.Fold)
	renamed, err := h.store.RenameBuffer(ctx, ev.Network, from, to, c.Fold)
	if err != nil {
		// Including two histories too large to merge: they stay as they
		// are, and the channel carries on in the buffer of its new name.
		h.errLog.persist.printf("irc[%s]: rename buffer %q to %q: %v", ev.Network, from, to, err)
	}
	stored, aerr := h.store.AppendFolded(ctx, ev.Network, to, c.Fold, storeMessage(ev))
	if aerr != nil {
		h.errLog.persist.printf("irc[%s]: persist RENAME to %q: %v", ev.Network, to, aerr)
	}
	newName := h.store.CanonicalBuffer(ctx, ev.Network, to, c.Fold)
	if renamed && oldName != newName {
		h.broadcast(envelope("buffer_renamed", 0, BufferRenamedData{Network: ev.Network, From: oldName, To: newName}))
	}
	if aerr == nil && stored.ID != 0 {
		h.broadcast(envelope("event", 0, h.eventDataFor(stored)))
	}
	h.bufferMutationMu.Unlock()

	h.noteRenamed(ev.Network, c, from, to)
	if renamed && oldName != newName {
		h.renameMute(ctx, ev.Network, oldName, newName)
	}
	h.swapAutojoin(ctx, c, ev.Network, from, to)
}

// confirmJoin runs when a JOIN of ours comes back: the saved autojoin list
// is brought up to date (persistAutojoin) and, when that JOIN confirms a
// CHANNEL_RENAMED redirect, what is stored under the old name follows.
//
// A rename we witnessed moved the buffer when the RENAME arrived
// (applyRename). One that happened while we were offline never sent us a
// RENAME: the redirect is the first we hear of it, and without this the
// channel's scrollback, read marker, reactions and mute would stay under
// the old name while new messages filled a second buffer.
func (h *Hub) confirmJoin(ctx context.Context, c Conn, ev irc.Event) {
	olds, to := h.persistAutojoin(ctx, c, ev)
	for _, old := range olds {
		h.moveBuffer(ctx, c, ev.Network, old, to)
	}
}

// moveBuffer renames (or merges) the stored buffer `from` to `to`, tells
// clients, and carries the mute over — what applyRename does for a live
// RENAME, without a RENAME line to record. Nothing stored under `from`:
// nothing happens.
func (h *Hub) moveBuffer(ctx context.Context, c Conn, network, from, to string) {
	if !validRename(c, from, to) || c.Fold(from) == c.Fold(to) {
		return
	}
	h.bufferMutationMu.Lock()
	oldName := h.store.CanonicalBuffer(ctx, network, from, c.Fold)
	renamed, err := h.store.RenameBuffer(ctx, network, from, to, c.Fold)
	if err != nil {
		h.errLog.persist.printf("irc[%s]: move buffer %q to %q: %v", network, from, to, err)
	}
	newName := h.store.CanonicalBuffer(ctx, network, to, c.Fold)
	moved := renamed && oldName != newName
	if moved {
		h.broadcast(envelope("buffer_renamed", 0, BufferRenamedData{Network: network, From: oldName, To: newName}))
	}
	h.bufferMutationMu.Unlock()
	h.noteRenamed(network, c, from, to)
	if moved {
		h.renameMute(ctx, network, oldName, newName)
	}
}

// swapAutojoin replaces a channel by another in the stored autojoin list,
// in ONE read-modify-write: a restart must rejoin the channel under the
// name it has now, and a failed write must leave the old entry (and its
// key) in place rather than neither. The key of the old entry is carried
// over unless the connection knows one for the new name. Best-effort and
// TryLock for the reasons spelled out in persistAutojoin.
func (h *Hub) swapAutojoin(ctx context.Context, c Conn, network, from, to string) {
	if !h.netOps.TryLock() {
		return
	}
	defer h.netOps.Unlock()
	key := c.ChannelKey(to)
	if !netconf.ValidChannelKey(key) {
		key = ""
	}
	if err := h.swapAutojoinLocked(ctx, network, from, to, key, c.Fold); err != nil {
		log.Printf("irc[%s]: persist autojoin %q -> %q: %v", network, from, to, err)
	}
}

// maxRenameRedirects bounds the redirects remembered per connection, and
// renameRedirectTTL how long one waits for its JOIN to come back. A redirect
// that outlives it was refused (banned, invite-only, full…) or lost; kept
// longer, an unrelated later join of that channel would be taken for its
// confirmation and replace the old saved channel.
const (
	maxRenameRedirects = 32
	renameRedirectTTL  = 30 * time.Second
)

// renameRedirect is a CHANNEL_RENAMED redirect awaiting its JOIN.
type renameRedirect struct {
	// froms are the saved names this redirect stands for: usually one, but
	// two saved names can redirect to the same channel, and a chain adds
	// its intermediate name (which may be saved too). Bounded.
	froms []string
	at    time.Time
}

// maxRedirectSources bounds the names one pending redirect carries.
const maxRedirectSources = 8

// addSources appends names not yet present, within the bound.
func addSources(froms []string, names ...string) []string {
	for _, n := range names {
		if len(froms) < maxRedirectSources && !slices.Contains(froms, n) {
			froms = append(froms, strings.Clone(n))
		}
	}
	return froms
}

// followRename handles "FAIL JOIN CHANNEL_RENAMED <old> <new> :…": the
// channel we tried to join has a new name ("server implementations MAY keep
// track of renames and send a FAIL JOIN CHANNEL_RENAMED message to clients
// attempting to join the old channel name"). Join the new name, as the
// spec's example does. One JOIN per FAIL the server sends, so it cannot be
// turned into a loop of our own making; a channel we are already in is left
// alone.
//
// The stored autojoin entry is NOT touched yet: the JOIN may fail (a full
// queue, a disconnect, a ban), and dropping the old name now would leave
// neither saved. The redirect is remembered instead, and the old entry is
// replaced by the new one when our own JOIN of the new name comes back
// (takeRedirect, from persistAutojoin).
func (h *Hub) followRename(ctx context.Context, c Conn, ev irc.Event) {
	from, to, ok := irc.RenameRedirect(ev.Msg, c.IsChannel, c.Fold)
	if !ok {
		return
	}
	folded := c.Fold(to)
	now := time.Now()
	h.mu.Lock()
	redirects := h.renameRedirects[ev.Network]
	if redirects == nil {
		redirects = make(map[string]renameRedirect)
		h.renameRedirects[ev.Network] = redirects
	}
	for k, r := range redirects {
		if now.Sub(r.at) > renameRedirectTTL {
			delete(redirects, k)
		}
	}
	// Every saved name this redirect stands for: the one we asked for, any
	// already waiting on the same destination (two saved names redirecting
	// to one channel), and — in a chain, where the name we were just
	// redirected away from was itself a pending destination (#old ->
	// #middle, now #middle -> #new) — the names behind that one too.
	sources := addSources(nil, from)
	if prev, chained := redirects[c.Fold(from)]; chained {
		sources = addSources(prev.froms, from)
		delete(redirects, c.Fold(from))
	}
	cur, pending := redirects[folded]
	if pending {
		sources = addSources(cur.froms, sources...)
	}
	_, _, joined := c.Channel(to)
	if !joined {
		if _, known := redirects[folded]; known || len(redirects) < maxRenameRedirects {
			redirects[folded] = renameRedirect{froms: sources, at: now}
		}
	} else {
		delete(redirects, folded)
	}
	h.mu.Unlock()
	if pending && !joined {
		// A JOIN for this destination is already on its way (another old
		// name redirected here a moment ago). The names are merged into its
		// record; a second JOIN would add nothing — and if it could not be
		// queued, its error path would throw away the record the first JOIN
		// is about to confirm.
		return
	}
	if joined {
		// Already in the destination (both names were saved, and the new
		// one was joined first): no JOIN is needed, and none will come back
		// to confirm the redirect — so the saved list is corrected now. Left
		// alone, an old entry would survive the user leaving the channel
		// and reopen it at the next start.
		for _, old := range sources {
			h.swapAutojoin(ctx, c, ev.Network, old, to)
			h.moveBuffer(ctx, c, ev.Network, old, to)
		}
		return
	}
	params := []string{to}
	// The key: the one the connection holds for the new name (the manager
	// has moved the attempted JOIN's key there), else the one saved for the
	// old name.
	key := c.ChannelKey(to)
	if !netconf.ValidChannelKey(key) {
		key = ""
	}
	if key == "" {
		key = h.joinKeyFor(ctx, c, ev.Network, from)
	}
	if key != "" {
		params = append(params, key)
	}
	if err := c.Send(&ircv4.Message{Command: "JOIN", Params: params}); err != nil {
		// Never sent: nothing will confirm it.
		h.mu.Lock()
		delete(h.renameRedirects[ev.Network], folded)
		h.mu.Unlock()
	}
}

// joinKeyFor returns the key to join a channel with: the one used on this
// connection if any, else the one saved with the network. The fallback is
// what a redirect after a reconnect needs — the automatic rejoin sends the
// saved key without the connection recording it, so a keyed channel renamed
// while we were away would otherwise be re-joined without its key and
// refused.
func (h *Hub) joinKeyFor(ctx context.Context, c Conn, network, channel string) string {
	if key := c.ChannelKey(channel); key != "" {
		if netconf.ValidChannelKey(key) {
			return key
		}
		return ""
	}
	stored, found, err := h.store.NetworkConfig(ctx, network)
	if err != nil || !found || stored.Oversized {
		return ""
	}
	nc, err := netconf.Parse([]byte(stored.Config))
	if err != nil {
		return ""
	}
	for ch, key := range nc.ChannelKeys {
		if c.Fold(ch) == c.Fold(channel) && netconf.ValidChannelKey(key) {
			return key
		}
	}
	return ""
}

// takeRedirect returns (and forgets) the saved names whose CHANNEL_RENAMED
// redirects led to our JOIN of channel — none when there was no redirect,
// or it is older than renameRedirectTTL: that JOIN was refused or lost, and
// this one is somebody's ordinary join.
func (h *Hub) takeRedirect(network, folded string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, ok := h.renameRedirects[network][folded]
	delete(h.renameRedirects[network], folded)
	if !ok || time.Since(r.at) > renameRedirectTTL {
		return nil
	}
	return r.froms
}

// renameMute carries a buffer's mute over to its new name. Mutes are kept by
// buffer key, in the synced filters the browsers and Web Push both go by;
// left under the old name, a muted channel would start notifying again the
// moment it was renamed.
func (h *Hub) renameMute(ctx context.Context, network, from, to string) {
	h.syncedSettingsMu.Lock()
	defer h.syncedSettingsMu.Unlock()
	v, present, err := h.store.SettingValue(ctx, filtersKey)
	if err != nil || !present {
		return
	}
	var d FiltersData
	if !isJSONObject(v) || json.Unmarshal([]byte(v), &d) != nil {
		return
	}
	oldKey, newKey := network+"\n"+from, network+"\n"+to
	if !slices.Contains(d.Mutes, oldKey) {
		return
	}
	kept := make([]string, 0, len(d.Mutes))
	for _, m := range d.Mutes {
		if m != oldKey && m != newKey {
			kept = append(kept, m)
		}
	}
	d.Mutes = append(kept, newKey)
	blob, err := json.Marshal(d)
	if err == nil {
		err = h.store.SetSetting(ctx, filtersKey, string(blob))
	}
	if err != nil {
		log.Printf("irc[%s]: moving the mute of %q to %q: %v", network, from, to, err)
		return
	}
	d.Seeded = true
	h.broadcast(envelope("filters", 0, d))
	h.notifyPushConfigChanged()
}

func (h *Hub) clearRedirects(network string) {
	h.mu.Lock()
	delete(h.renameRedirects, network)
	delete(h.renamedTo, network)
	h.mu.Unlock()
}

// maxRenamedTo bounds the renames remembered per connection.
const maxRenamedTo = 64

// renamedName is where a channel name went, and when.
type renamedName struct {
	to string
	at time.Time
}

// noteRenamed remembers that a channel changed its name on this connection,
// for the history requests still in flight under the old one.
func (h *Hub) noteRenamed(network string, c Conn, from, to string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	m := h.renamedTo[network]
	if m == nil {
		m = make(map[string]renamedName)
		h.renamedTo[network] = m
	}
	if _, known := m[c.Fold(from)]; known || len(m) < maxRenamedTo {
		m[c.Fold(from)] = renamedName{to: strings.Clone(to), at: time.Now()}
	}
}

// renamedTarget returns the name a history batch's target goes by now.
// asOf is when the batch was asked for. A CHATHISTORY reply that was
// already open, or requested, when the channel was renamed still names the
// OLD channel; filing its lines there would recreate the buffer the rename
// just moved and split the conversation again, and the follow-up request
// would ask for the old name.
//
// Only a rename LATER than asOf applies. The old name is free once the
// channel has left it, and may be taken by a different channel: history
// requested for THAT one — after the rename — is about the new holder of
// the name and stays where it is. Followed through a few renames in a row;
// a name never renamed is returned as is.
func (h *Hub) renamedTarget(network string, c Conn, target string, asOf time.Time) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	m := h.renamedTo[network]
	for hops := 0; hops < 4 && len(m) > 0; hops++ {
		next, ok := m[c.Fold(target)]
		if !ok || !asOf.Before(next.at) {
			break
		}
		target = next.to
	}
	return target
}
