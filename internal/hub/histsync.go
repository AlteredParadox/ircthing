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
	"strconv"
	"strings"
	"time"

	"ircthing/internal/irc"
	"ircthing/internal/store"
)

// Chathistory request bookkeeping (draft/chathistory,
// https://ircv3.net/specs/extensions/chathistory, fetched 2026-12-17).
//
// We issue four kinds of CHATHISTORY request and each reply batch has to be
// finished differently, but a reply does not say which request it answers
// (labeled-response would, where offered; this works everywhere). A server
// answers the commands of one connection in order, so per target the oldest
// outstanding request is the one the next batch — or FAIL — for that target
// belongs to: a FIFO of kinds per folded target. Should the two ever fall
// out of step (a request the server silently drops), the worst case is a
// batch finished as the wrong kind — a resume page not followed up, or a
// history_changed instead of history_older — and the state is discarded
// with the connection.

// histKind is what a CHATHISTORY reply batch answers.
type histKind uint8

const (
	// histAfter is a resume after reconnect (AFTER <newest stored>): paged
	// forward until the gap is closed. Also the kind of a batch nobody
	// asked for.
	histAfter histKind = iota
	// histLatest is the newest page of a target we held nothing of
	// (LATEST *): a first join, or a conversation found via TARGETS.
	histLatest
	// histBefore is a page older than everything stored (BEFORE <oldest
	// stored>), fetched when the user asks for it.
	histBefore
	// histTargets marks the draft/chathistory-targets batch itself.
	histTargets
)

const (
	// maxPendingPerTarget bounds one target's FIFO; real use is one or two.
	maxPendingPerTarget = 8
	// maxTargetDiscoveries bounds how many unknown conversations one
	// TARGETS reply may open (one LATEST request and one new buffer each).
	maxTargetDiscoveries = 50
	// targetsLookback is the TARGETS window on a network we have never
	// asked before; targetsOverlap re-covers the end of the previous window
	// to absorb clock skew between us and the server.
	targetsLookback = 7 * 24 * time.Hour
	targetsOverlap  = 2 * time.Minute
)

// histSync is one network's connection-scoped chathistory bookkeeping,
// reset on every new connection. Guarded by h.mu.
type histSync struct {
	// endTagSeen records that this server has sent draft/chathistory-end at
	// least once on this connection. From then on the tag — not whether a
	// page came back full — says whether more history follows (see
	// moreHistory).
	endTagSeen bool
	// pending is the per-target FIFO of outstanding request kinds.
	pending map[string][]histKind
	// beforeBusy marks targets with a BEFORE in flight; beforeDone those the
	// server has nothing older for (an empty or end-tagged reply, or a FAIL).
	beforeBusy map[string]bool
	beforeDone map[string]bool
	// targetsUntil is the upper bound (unix ms) of the outstanding TARGETS
	// request, 0 when none; discovered counts the conversations it opened.
	targetsUntil int64
	discovered   int
}

// histStateLocked returns the network's bookkeeping, creating it. Caller
// holds h.mu.
func (h *Hub) histStateLocked(network string) *histSync {
	hs := h.histSync[network]
	if hs == nil {
		hs = &histSync{
			pending:    make(map[string][]histKind),
			beforeBusy: make(map[string]bool),
			beforeDone: make(map[string]bool),
		}
		h.histSync[network] = hs
	}
	return hs
}

func (h *Hub) clearHistSync(network string) {
	h.mu.Lock()
	delete(h.histSync, network)
	h.mu.Unlock()
}

// noteHistEndTag records that the server uses draft/chathistory-end.
func (h *Hub) noteHistEndTag(network string) {
	h.mu.Lock()
	h.histStateLocked(network).endTagSeen = true
	h.mu.Unlock()
}

func (h *Hub) histEndTagSeen(network string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	hs := h.histSync[network]
	return hs != nil && hs.endTagSeen
}

// moreHistory decides whether a finished replay batch may be followed by
// more history. The spec (2026-05): servers "MAY return more or fewer
// [messages than the limit] due to implementation constraints. The
// draft/chathistory-end tag indicates whether more messages are available."
//
//   - The batch carried the tag: no.
//   - This server is known to send the tag (seen earlier on this
//     connection) and did not: yes, whatever the page size, as long as the
//     page was not empty — a short page is then just a short page.
//   - Otherwise the pre-tag heuristic: only a full page suggests more.
//     Paging "until empty" instead would cost a tag-less server one extra
//     request per target on every reconnect.
func (h *Hub) moreHistory(network string, b *histBatch, pageSize int) bool {
	switch {
	case b.end:
		return false
	case h.histEndTagSeen(network):
		return b.count > 0
	default:
		return b.count >= pageSize
	}
}

// expectHistory records an outstanding request BEFORE it is sent (the reply
// is consumed on another goroutine when a session issued the request, and
// must not find the FIFO empty); unexpectHistory takes it back when the
// send failed. Both bound the bookkeeping: a target or FIFO over the cap is
// simply not tracked, and its batch then closes as a plain resume page.
func (h *Hub) expectHistory(network, folded string, kind histKind) {
	h.mu.Lock()
	defer h.mu.Unlock()
	hs := h.histStateLocked(network)
	q, known := hs.pending[folded]
	if (!known && len(hs.pending) >= maxBackfillTargets) || len(q) >= maxPendingPerTarget {
		return
	}
	hs.pending[folded] = append(q, kind)
}

func (h *Hub) unexpectHistory(network, folded string, kind histKind) {
	h.mu.Lock()
	defer h.mu.Unlock()
	hs := h.histSync[network]
	if hs == nil {
		return
	}
	q := hs.pending[folded]
	for i := len(q) - 1; i >= 0; i-- { // the newest entry of that kind is ours
		if q[i] == kind {
			q = append(q[:i], q[i+1:]...)
			break
		}
	}
	if len(q) == 0 {
		delete(hs.pending, folded)
	} else {
		hs.pending[folded] = q
	}
}

// claimHistory pops the oldest outstanding request kind for a target: the
// one the reply now starting belongs to. Nothing outstanding means a batch
// we did not ask for, treated as a resume page.
func (h *Hub) claimHistory(network, folded string) histKind {
	h.mu.Lock()
	defer h.mu.Unlock()
	hs := h.histSync[network]
	if hs == nil || len(hs.pending[folded]) == 0 {
		return histAfter
	}
	q := hs.pending[folded]
	kind := q[0]
	if len(q) == 1 {
		delete(hs.pending, folded)
	} else {
		hs.pending[folded] = q[1:]
	}
	return kind
}

// requestAfter resumes target after the given point; requestLatest fetches
// the newest page of a target we hold nothing of.
func (h *Hub) requestAfter(c Conn, target string, sinceMs int64, msgid string) {
	folded := c.Fold(target)
	h.expectHistory(c.Name(), folded, histAfter)
	if !c.RequestChatHistory(target, sinceMs, msgid) {
		h.unexpectHistory(c.Name(), folded, histAfter)
	}
}

func (h *Hub) requestLatest(c Conn, target string) {
	folded := c.Fold(target)
	h.expectHistory(c.Name(), folded, histLatest)
	if !c.RequestHistoryLatest(target) {
		h.unexpectHistory(c.Name(), folded, histLatest)
	}
}

// markJoinHistoryRead keeps the page fetched on a first join from showing
// up as that many unread messages: it was said before we were looking at
// the channel at all.
//
// Only on a network WITHOUT draft/read-marker. With it the read position is
// the account's, shared by every client and reported by the server right
// after the JOIN; inventing a newer local one would put this device ahead
// of the others for good (markers only move forward), so there the server's
// answer stands, including "never read". And never for a conversation
// discovered via TARGETS: a direct message that arrived while we were away
// is exactly what unread means.
func (h *Hub) markJoinHistoryRead(ctx context.Context, c Conn, b *histBatch) {
	if c.CapEnabled("draft/read-marker") {
		return
	}
	canon := h.store.CanonicalBuffer(ctx, c.Name(), b.target, c.Fold)
	if mk, err := h.store.ReadMarker(ctx, c.Name(), canon); err != nil || !mk.IsZero() {
		return
	}
	if err := h.store.SetReadMarker(ctx, c.Name(), canon, time.UnixMilli(b.lastTS)); err != nil {
		log.Printf("irc[%s]: marking first-join history read: %v", c.Name(), err)
	}
}

// targetsSettingKey is where a network's TARGETS watermark is kept: the
// upper bound (unix ms) of the last window the server answered for.
func targetsSettingKey(network string) string { return "chathistory_targets_until:" + network }

// requestTargets asks, once per registration, which targets have history
// newer than the last window we asked about. The window starts at a
// PERSISTED watermark rather than at the newest stored message: a query the
// user closed (purging its rows) would otherwise fall back inside the window
// and be re-opened by every reconnect.
func (h *Hub) requestTargets(ctx context.Context, c Conn) {
	if !c.CapEnabled("draft/chathistory") {
		return
	}
	now := time.Now().UnixMilli()
	from := now - targetsLookback.Milliseconds()
	if v, err := h.store.Setting(ctx, targetsSettingKey(c.Name())); err == nil && v != "" {
		if ms, perr := strconv.ParseInt(v, 10, 64); perr == nil && ms > 0 && ms <= now {
			from = ms - targetsOverlap.Milliseconds()
		}
	}
	h.mu.Lock()
	hs := h.histStateLocked(c.Name())
	hs.targetsUntil, hs.discovered = now, 0
	h.mu.Unlock()
	if !c.RequestHistoryTargets(from, now) {
		h.mu.Lock()
		hs.targetsUntil = 0
		h.mu.Unlock()
	}
}

// onHistoryTarget handles one "CHATHISTORY TARGETS <name> <time>" line: a
// correspondent we hold no buffer for gets its latest page fetched, which
// creates the query buffer through the ordinary replay path. Channels are
// left to their JOIN, and a target we already hold was resumed by backfill.
func (h *Hub) onHistoryTarget(ctx context.Context, c Conn, ev irc.Event, b *histBatch) {
	if ev.Msg.Param(0) != "TARGETS" {
		return
	}
	b.count++
	if t, err := time.Parse(time.RFC3339Nano, ev.Msg.Param(2)); err == nil {
		if ms := t.UnixMilli(); ms > b.lastTS {
			b.lastTS = ms // newest target time seen, see finishTargets
		}
	}
	name := clampDetach(ev.Msg.Param(1))
	if !plainNick(name) || c.IsChannel(name) || isServerBuffer(name) || c.Fold(name) == c.Fold(c.Nick()) {
		return
	}
	if _, known, err := h.store.FindBuffer(ctx, ev.Network, name, c.Fold); err != nil || known {
		return
	}
	if h.recentlyClosed(ev.Network, c.Fold(name)) {
		return
	}
	h.mu.Lock()
	hs := h.histStateLocked(ev.Network)
	allowed := hs.discovered < maxTargetDiscoveries
	if allowed {
		hs.discovered++
	}
	h.mu.Unlock()
	if allowed {
		h.requestLatest(c, name)
	}
}

// plainNick reports whether a server-supplied TARGETS name is safe to use
// as a nickname parameter and buffer name: non-empty, bounded, and free of
// separators, mask characters and framing bytes.
func plainNick(name string) bool {
	return name != "" && len(name) <= 64 && !strings.ContainsAny(name, " ,*?!@\r\n\x00")
}

// finishTargets advances the TARGETS watermark once the server has
// answered. A reply that filled the whole page may have been cut short —
// the listing runs oldest-first from the window's start — so the watermark
// then only moves to the newest target time it actually covered, and the
// next registration continues from there.
func (h *Hub) finishTargets(ctx context.Context, c Conn, b *histBatch) {
	h.mu.Lock()
	hs := h.histStateLocked(c.Name())
	until := hs.targetsUntil
	hs.targetsUntil = 0
	h.mu.Unlock()
	if until == 0 {
		return // not a reply to a request of ours
	}
	if !b.end && b.count >= c.HistoryPageSize() && b.lastTS > 0 && b.lastTS < until {
		until = b.lastTS
	}
	if err := h.store.SetSetting(ctx, targetsSettingKey(c.Name()), strconv.FormatInt(until, 10)); err != nil {
		log.Printf("irc[%s]: saving the chathistory TARGETS watermark: %v", c.Name(), err)
	}
}

// upstreamOlder reports, for a buffer whose LOCAL history is exhausted,
// whether the server may hold older messages (more) and whether a fetch for
// them is already in flight (pending).
func (h *Hub) upstreamOlder(network, buffer string) (more, pending bool) {
	c := h.network(network)
	if c == nil || isServerBuffer(buffer) || !c.CapEnabled("draft/chathistory") {
		return false, false
	}
	key := c.Fold(buffer)
	h.mu.Lock()
	defer h.mu.Unlock()
	hs := h.histSync[network]
	if hs == nil {
		return true, false
	}
	return !hs.beforeDone[key], hs.beforeBusy[key]
}

// Outcomes of fetchOlder.
const (
	olderRequested   = iota // a BEFORE went out (or one already was)
	olderUnavailable        // no chathistory on this network / for this buffer
	olderExhausted          // the server has nothing older
	olderSendFailed         // could not be queued; try again
)

// fetchOlder asks the server for the page of history older than everything
// stored for buffer. It is only ever called for an explicit user action
// ("load older history from the server"): chaining it to ordinary scrollback
// paging would let one scroll gesture pull a channel's entire server-side
// history into the database page by page. The result arrives as a
// history_older push.
func (h *Hub) fetchOlder(ctx context.Context, network, buffer string) int {
	c := h.network(network)
	if c == nil || isServerBuffer(buffer) || !c.CapEnabled("draft/chathistory") {
		return olderUnavailable
	}
	// The oldest stored row is the anchor (After the zero cursor, ascending).
	oldest, err := h.store.After(ctx, network, buffer, store.Cursor{}, 1)
	if err != nil || len(oldest) == 0 {
		return olderUnavailable
	}
	key := c.Fold(buffer)
	h.mu.Lock()
	hs := h.histStateLocked(network)
	switch {
	case hs.beforeDone[key]:
		h.mu.Unlock()
		return olderExhausted
	case hs.beforeBusy[key]:
		h.mu.Unlock()
		return olderRequested
	case len(hs.beforeBusy) >= maxBackfillTargets:
		h.mu.Unlock()
		return olderSendFailed
	}
	hs.beforeBusy[key] = true
	h.mu.Unlock()

	h.expectHistory(network, key, histBefore)
	if !c.RequestHistoryBefore(buffer, oldest[0].Time.UnixMilli(), oldest[0].MsgID) {
		h.unexpectHistory(network, key, histBefore)
		h.mu.Lock()
		delete(hs.beforeBusy, key)
		h.mu.Unlock()
		return olderSendFailed
	}
	return olderRequested
}

// finishBefore closes out a BEFORE: it tells clients how many older
// messages arrived and whether asking again can yield more. An empty or
// end-tagged page (or a FAIL) marks the target exhausted for the rest of
// the connection.
func (h *Hub) finishBefore(ctx context.Context, c Conn, target string, count int, end bool) {
	key := c.Fold(target)
	more := count > 0 && !end
	h.mu.Lock()
	hs := h.histStateLocked(c.Name())
	delete(hs.beforeBusy, key)
	if !more && len(hs.beforeDone) < maxBackfillTargets {
		hs.beforeDone[key] = true
	}
	h.mu.Unlock()
	h.broadcast(envelope("history_older", 0, HistoryOlderData{
		Network: c.Name(),
		Buffer:  h.store.CanonicalBuffer(ctx, c.Name(), target, c.Fold),
		Count:   count,
		More:    more,
	}))
}

// historyFailed pairs a FAIL CHATHISTORY with the request it answers. The
// codes that concern one target carry it after the subcommand ("FAIL
// CHATHISTORY INVALID_TARGET <subcommand> <target> :…"); the request is
// popped like a reply batch would, and a failed BEFORE ends the fetch.
func (h *Hub) historyFailed(ctx context.Context, c Conn, ev irc.Event) {
	switch ev.Msg.Param(1) {
	case "INVALID_TARGET", "MESSAGE_ERROR", "INVALID_MSGREFTYPE":
	default:
		return
	}
	if len(ev.Msg.Params) < 5 { // CHATHISTORY, code, subcommand, target, description
		return
	}
	target := clampDetach(ev.Msg.Param(3))
	if target == "" {
		return
	}
	if kind := h.claimHistory(ev.Network, c.Fold(target)); kind == histBefore {
		h.finishBefore(ctx, c, target, 0, true)
	}
}
