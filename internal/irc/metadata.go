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

package irc

import (
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	ircv4 "gopkg.in/irc.v4"
)

// draft/metadata-2 (https://ircv3.net/specs/extensions/metadata, work in
// progress, fetched 2026-12-17), READ side only: we subscribe to the two
// keys we show — a user's display name and avatar — and keep what the
// server tells us about the people we share channels with. Setting our own
// metadata is not implemented.
//
//	C: METADATA * SUB avatar display-name
//	S: METADATA <Target> <Key> <Visibility> <Value>
//
// "Clients that request the metadata capability MUST be able to handle
// incoming METADATA messages. After negotiating this capability, servers MAY
// send this message to clients at any time" — for any key, subscribed or
// not; keys we do not show are ignored.

const metadataCap = "draft/metadata-2"

// The keys we subscribe to, as listed in the IRCv3 registry
// (https://ircv3.net/registry#metadata-keys): "avatar" is an image URL,
// optionally with a {size} placeholder; "display-name" an alternative name
// to show for the user.
const (
	metaAvatar      = "avatar"
	metaDisplayName = "display-name"
)

// Bounds on what is kept per user and how many users have an entry.
const (
	maxMetaDisplayName = 128
	maxMetaAvatar      = 512
	maxMetaUsers       = 8192
)

// userMeta is the metadata we keep for one user.
type userMeta struct {
	displayName string
	avatar      string
}

// metadataSubscribe is sent once the capability is on: without a
// subscription the server tells us nothing ("By default, this subscription
// list is empty").
func metadataSubscribe() *ircv4.Message {
	return newMsg("METADATA", "*", "SUB", metaAvatar, metaDisplayName)
}

// serviceMetadata does the connection's own metadata work, once per inbound
// line (in is nil when called at registration): subscribe if we have not,
// note what the line asks to be synced, and send the syncs that are due.
//
// It runs on the READ loop, so it must never wait: try queues a message
// without blocking and reports whether it could. The ordinary send blocks
// until the paced writer has room, and after a burst — a netjoin, a big
// paste's rate-limit debt — that can be a long time in which the reader
// would not read the server's PING, let alone answer it. Whatever cannot
// be queued now simply stays pending and is tried again on the next line:
// the subscription (metaSubscribed stays false), each due sync (it stays
// waiting).
//
// Nothing is synced before the subscription has actually been queued: a
// sync with no keys subscribed syncs nothing.
func (m *Manager) serviceMetadata(in *ircv4.Message, try func(*ircv4.Message) bool, now time.Time) {
	if !m.CapEnabled(metadataCap) {
		m.metaSubscribed = false // subscribed again if the capability returns
		return
	}
	if in != nil {
		switch in.Command {
		case "774": // RPL_METADATASYNCLATER
			m.noteSyncLater(in, now)
		case "366": // a member list is complete
			m.noteNamesComplete(in.Param(1), now)
		}
	}
	if !m.metaSubscribed {
		if !try(metadataSubscribe()) {
			return
		}
		m.metaSubscribed = true
	}
	for target, s := range m.metaSyncs {
		if !s.waiting || now.Before(s.due) {
			continue
		}
		if !try(newMsg("METADATA", target, "SYNC")) {
			return // no room: this one and the rest stay waiting
		}
		s.waiting = false
	}
}

// clampMeta bounds and detaches a value; an over-long one is dropped whole
// rather than cut (half a URL is not a URL, half a name misleads).
func clampMeta(v string, limit int) string {
	if len(v) > limit {
		return ""
	}
	return strings.Clone(v)
}

// cleanDisplayName returns a display name fit to show next to a nick, or ""
// (unset): trimmed, bounded, valid UTF-8, and free of control and
// formatting characters — a name is not a place for mIRC colors, line
// breaks, or the bidirectional overrides that make one name read as another.
func cleanDisplayName(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || len(v) > maxMetaDisplayName || !utf8.ValidString(v) {
		return ""
	}
	for _, r := range v {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ""
		}
	}
	return strings.Clone(v)
}

// metadataLine reads the three shapes in which a server tells us a key's
// value, and reports whether the line is one of them:
//
//	METADATA <Target> <Key> <Visibility> [<Value>]         the notification
//	761 RPL_KEYVALUE  <client> <Target> <Key> <Visibility> :<Value>
//	766 RPL_KEYNOTSET <client> <Target> <Key> :key not set
//
// The published draft/metadata-2 text notifies with METADATA messages and
// uses the numerics for replies; servers following the next revision of the
// draft (Ergo 2.19 does, while still advertising draft/metadata-2) notify
// with the numerics as well. Reading both costs nothing: either way the
// line states what the key's value now is.
func metadataLine(m *ircv4.Message) (target, key, value string, ok bool) {
	p := m.Params
	switch m.Command {
	case "METADATA":
		if len(p) < 3 {
			return "", "", "", false
		}
		if len(p) > 3 {
			value = p[3]
		}
		return p[0], p[1], value, true
	case "761":
		if len(p) < 5 {
			return "", "", "", false
		}
		return p[1], p[2], p[4], true
	case "766":
		if len(p) < 3 {
			return "", "", "", false
		}
		return p[1], p[2], "", true
	}
	return "", "", "", false
}

// MetadataShown reports whether a line changes a metadata key we display —
// the hub's cue to have member lists refreshed.
func MetadataShown(m *ircv4.Message) bool {
	_, key, _, ok := metadataLine(m)
	return ok && (key == metaAvatar || key == metaDisplayName)
}

// setMeta applies a metadata line (see metadataLine) for a user target. A
// missing or empty value unsets the key. It reports whether what we keep
// changed. Only users we can see in a channel get an entry, so the table is
// bounded by the roster (and by maxMetaUsers). Caller holds r.mu.
func (r *roster) setMeta(m *ircv4.Message) bool {
	target, key, value, ok := metadataLine(m)
	if !ok || (key != metaAvatar && key != metaDisplayName) {
		return false
	}
	target = clampRoster(target)
	if r.isup.IsChannel(target) {
		return false // channel metadata: nothing we show yet
	}
	k := r.isup.Fold(target)
	cur, known := r.meta[k]
	next := cur
	switch key {
	case metaAvatar:
		next.avatar = clampMeta(value, maxMetaAvatar)
	case metaDisplayName:
		next.displayName = cleanDisplayName(value)
	}
	if next == cur {
		return false
	}
	if next == (userMeta{}) {
		delete(r.meta, k)
		return true
	}
	if !known && (len(r.meta) >= maxMetaUsers || !r.visibleLocked(k)) {
		return false
	}
	r.meta[k] = next
	return true
}

// visibleLocked reports whether the folded nick is in any channel we track.
func (r *roster) visibleLocked(key string) bool {
	for _, st := range r.chans {
		if _, ok := st.members[key]; ok {
			return true
		}
		if _, ok := st.pending[key]; ok {
			return true
		}
	}
	return false
}

// withMeta fills a member's display name and avatar in from the table.
func (r *roster) withMeta(key string, m Member) Member {
	if meta, ok := r.meta[key]; ok {
		m.DisplayName, m.Avatar = meta.displayName, meta.avatar
	}
	return m
}

// Postponed synchronization: "774 RPL_METADATASYNCLATER <Target>
// [<RetryAfter>]" means the target has metadata the server could not send
// now; "the client SHOULD wait at least that many seconds before sending the
// sync request". The due times are kept here and served from the read loop
// (dueMetadataSyncs), like the other deferred work of the connection.

// maxMetaSyncs bounds the targets waiting for a sync, maxMetaSyncDelay how
// far ahead a server may push one, and metaSyncAttempts how many times in a
// row one sync is retried when the server keeps answering "later".
const (
	maxMetaSyncs     = 256
	maxMetaSyncDelay = 10 * time.Minute
	metaSyncAttempts = 5
)

type metaSync struct {
	due      time.Time
	attempts int
	waiting  bool
}

// noteSyncLater records a 774. Caller is the connection goroutine.
func (m *Manager) noteSyncLater(in *ircv4.Message, now time.Time) {
	target := clampRoster(in.Param(1))
	if target == "" {
		return
	}
	delay := time.Second
	if n, err := strconv.Atoi(in.Param(2)); err == nil && n > 0 {
		delay = min(time.Duration(n)*time.Second, maxMetaSyncDelay)
	}
	key := m.isup.Fold(target)
	s, known := m.metaSyncs[key]
	if !known {
		if !m.metaSyncRoom() {
			return
		}
		s = &metaSync{}
		m.metaSyncs[key] = s
	}
	// attempts counts the times in a row the server has put this sync off;
	// a fresh reason to sync (noteNamesComplete, a join flood) starts over.
	if s.attempts >= metaSyncAttempts {
		return // the server keeps putting us off: stop asking
	}
	s.attempts++
	s.due, s.waiting = now.Add(delay), true
}

// A user who joins a channel we are in may have had metadata all along, and
// nothing tells us: the server reports CHANGES of people we can see, and
// their existing values only to whoever does the joining. So we ask —
// "METADATA <nick> SYNC" — for each newcomer, within a budget: a netjoin of
// hundreds must not turn into hundreds of requests. Past the budget one
// "METADATA <channel> SYNC" (which covers every member) is scheduled for
// the channel instead.

const (
	metaJoinBurst    = 20               // per-user syncs allowed at once
	metaJoinRefill   = 2 * time.Second  // one more allowed per this interval
	metaChannelDelay = 10 * time.Second // the channel sync after a flood
)

// joinSync asks for the metadata of a user who just joined channel, through
// try (non-blocking, see serviceMetadata). When the budget is spent — or the
// request cannot be queued right now — a sync of the whole channel is
// scheduled instead, which covers the newcomer too. Nothing is asked before
// we have subscribed. Caller is the connection goroutine.
func (m *Manager) joinSync(nick, channel string, now time.Time, try func(*ircv4.Message) bool) {
	if !m.CapEnabled(metadataCap) {
		return
	}
	if !m.metaJoinAt.IsZero() {
		m.metaJoinTokens = min(metaJoinBurst, m.metaJoinTokens+int(now.Sub(m.metaJoinAt)/metaJoinRefill))
	} else {
		m.metaJoinTokens = metaJoinBurst
	}
	if m.metaSubscribed && m.metaJoinTokens > 0 && try(newMsg("METADATA", clampRoster(nick), "SYNC")) {
		m.metaJoinTokens--
		m.metaJoinAt = now
		return
	}
	key := m.isup.Fold(clampRoster(channel))
	if s, known := m.metaSyncs[key]; known {
		if !s.waiting {
			s.due, s.waiting, s.attempts = now.Add(metaChannelDelay), true, 0
		}
	} else if m.metaSyncRoom() {
		m.metaSyncs[key] = &metaSync{due: now.Add(metaChannelDelay), waiting: true}
	}
}

// noteNamesComplete schedules a sync of a channel whose member list has just
// been completed (366). That is when we first know who is in it — and so
// the first moment the metadata of the people ALREADY there can be kept:
// values are only stored for members we can see (setMeta), and under
// no-implicit-names the list is not fetched until the channel is looked at.
// It also covers a join the server processed before our subscription
// reached it. Bounded like the other syncs. Connection goroutine only.
func (m *Manager) noteNamesComplete(channel string, now time.Time) {
	channel = clampRoster(channel)
	if channel == "" {
		return
	}
	key := m.isup.Fold(channel)
	s, known := m.metaSyncs[key]
	if !known {
		if !m.metaSyncRoom() {
			return
		}
		s = &metaSync{}
		m.metaSyncs[key] = s
	}
	if !s.waiting {
		s.due, s.waiting, s.attempts = now, true, 0
	}
}

// metaSyncRoom reports whether another sync target can be tracked, making
// room first if the table is full: entries that are not waiting — their
// request has gone out and nothing is pending — are only kept for their
// deferral count, and are dropped. Without that a long-lived connection
// would fill the table with channels long since synced (or left) and never
// sync another.
func (m *Manager) metaSyncRoom() bool {
	if len(m.metaSyncs) < maxMetaSyncs {
		return true
	}
	for key, s := range m.metaSyncs {
		if !s.waiting {
			delete(m.metaSyncs, key)
		}
	}
	return len(m.metaSyncs) < maxMetaSyncs
}

// dueMetadataSyncs takes every sync whose time has come, as if each could
// be queued — what serviceMetadata does when the lane has room. For tests.
func (m *Manager) dueMetadataSyncs(now time.Time) []*ircv4.Message {
	var out []*ircv4.Message
	for target, s := range m.metaSyncs {
		if s.waiting && !now.Before(s.due) {
			s.waiting = false
			out = append(out, newMsg("METADATA", target, "SYNC"))
		}
	}
	return out
}

// noteUnseen adds key to unseen if we hold metadata for it. Caller holds
// r.mu.
func (r *roster) noteUnseen(unseen map[string]struct{}, key string) {
	if _, ok := r.meta[key]; ok {
		unseen[key] = struct{}{}
	}
}

// dropMetaUnseen forgets the metadata of those in gone whom we no longer
// share a channel with: the server stops telling us about their changes,
// so what we hold would go stale. They are the people a PART or KICK line
// may have taken out of our sight, collected while the line was applied
// (memberLeft). It empties gone. Caller holds r.mu.
//
// The work is bounded by the roster's own size, whatever the line that
// caused it: each channel is checked against the candidates from whichever
// side is smaller, so the total is at most one pass over every member we
// track (maxRosterMembers), once per line, not candidates times channels.
func (r *roster) dropMetaUnseen(gone map[string]struct{}) {
	for _, st := range r.chans {
		if len(gone) == 0 {
			return
		}
		st.strike(gone)
	}
	for k := range gone {
		delete(r.meta, k)
	}
}

// strike takes out of gone everyone who is in the channel, as a member or
// in a NAMES reply still arriving. It goes through whichever is smaller,
// the channel or gone.
func (st *channelState) strike(gone map[string]struct{}) {
	if len(gone) > len(st.members)+len(st.pending) {
		for k := range st.members {
			delete(gone, k)
		}
		for k := range st.pending {
			delete(gone, k)
		}
		return
	}
	for k := range gone {
		_, member := st.members[k]
		_, pending := st.pending[k]
		if member || pending {
			delete(gone, k)
		}
	}
}
