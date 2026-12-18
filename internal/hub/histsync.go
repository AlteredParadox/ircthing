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
	"strconv"
	"strings"
	"time"

	"ircthing/internal/irc"
	"ircthing/internal/store"

	ircv4 "gopkg.in/irc.v4"
)

// Chathistory request bookkeeping (draft/chathistory,
// https://ircv3.net/specs/extensions/chathistory, fetched 2026-12-17).
//
// We issue several kinds of CHATHISTORY request and each reply batch has to
// be finished differently, but a reply does not say which request it answers
// (labeled-response would, where offered; this works everywhere). A server
// answers the commands of one connection in order, so per target the oldest
// outstanding request is the one the next batch — or FAIL — for that target
// belongs to: a FIFO of kinds per folded target.
//
// That only holds if the FIFO is in WIRE order, and requests come from two
// goroutines (the hub loop, and sessions asking for older history). So
// recording a kind and enqueueing its command are one step under
// h.histSendMu (see sendHistory); Conn's request methods never block.
// Should the two still fall out of step (a request the server silently
// drops), the worst case is a batch finished as the wrong kind, and the
// state is discarded with the connection.

// histKind is what a CHATHISTORY reply batch answers.
type histKind uint8

const (
	// histAfter is a resume after reconnect (AFTER <newest stored>): paged
	// forward until the gap is closed.
	histAfter histKind = iota
	// histLatest is the newest page of a channel we held nothing of
	// (LATEST *), fetched on a first join.
	histLatest
	// histDiscover is the newest page of a conversation TARGETS told us
	// about and we hold no buffer for (LATEST *). Finished like histLatest,
	// and its completion is what lets the TARGETS watermark move past it.
	histDiscover
	// histBefore is a page older than everything stored (BEFORE <oldest
	// stored>), fetched when the user asks for it.
	histBefore
	// histTargets marks the draft/chathistory-targets batch itself.
	histTargets
	// histReopen is the history of a conversation the user purged that has
	// since had new activity (AFTER <its purge cutoff>): only what was said
	// after the purge comes back. It resolves a discovery like histDiscover
	// and is paged forward like a resume.
	histReopen
	// histUnasked is a chathistory batch no request of ours is waiting for
	// — the late reply to a request that timed out, or something a server
	// volunteers. Its lines are stored and announced like any replay, but
	// nothing is concluded from it and it is never paged on from: its
	// timestamps say nothing about where our own resume stands.
	histUnasked
)

const (
	// maxPendingPerTarget bounds one target's FIFO; real use is one or two.
	maxPendingPerTarget = 8
	// maxTargetDiscoveries bounds how many unknown conversations one
	// TARGETS round may open (one LATEST request and one new buffer each).
	// Not below the largest page a reply can have (100), so the bound only
	// bites on a server that ignores our limit; what it skips holds the
	// watermark back rather than being lost.
	maxTargetDiscoveries = 100
	// targetsLookback is the TARGETS window on a network we have never
	// asked before.
	targetsLookback = 7 * 24 * time.Hour
	// histReplyTTL is how long a request waits for its reply before it is
	// presumed lost and gives up its place in the FIFO. Until then the place
	// is kept whatever else happens — replies come in the order requests
	// went out, so every sent request must stay attributable — and without
	// the limit one lost reply would shift every later reply for the target
	// onto the wrong request for the rest of the connection.
	histReplyTTL = 2 * time.Minute
	// maxTargetsRounds bounds the TARGETS pages fetched per registration.
	// One page is often not the whole window: channels and conversations we
	// already hold count toward its limit, so someone in many busy channels
	// would otherwise never get past them to the stranger who wrote while
	// we were away.
	maxTargetsRounds = 10
	// beforeBusyTTL is how long a BEFORE may stay "in flight" without a
	// reply before another may be sent. Without it a request the server
	// never answers (or fails without naming the target) would leave "load
	// older history" acknowledged but dead until the next reconnect.
	beforeBusyTTL = 30 * time.Second
)

// pendingHist is one request awaiting its reply.
type pendingHist struct {
	kind histKind
	at   time.Time
	// to is the channel's name now, when it was renamed after this request
	// was sent ("" otherwise). The reply will still name the channel as the
	// request did, and belongs under the new name. See noteRenamed.
	to string
}

// histSync is one network's connection-scoped chathistory bookkeeping,
// reset on every new connection. Guarded by h.mu.
type histSync struct {
	// pending is the per-target FIFO of outstanding requests.
	pending map[string][]pendingHist
	// beforeBusy records when a BEFORE for a target was sent and is still
	// unanswered; beforeDone the targets the server has nothing older for
	// (an empty or end-tagged reply, or a FAIL naming it).
	beforeBusy map[string]time.Time
	beforeDone map[string]bool
	// targets is the TARGETS round in progress, nil when there is none;
	// targetsRounds counts the rounds run on this connection.
	targets       *targetsRound
	targetsRounds int
}

// targetsRound tracks one CHATHISTORY TARGETS request until its watermark
// can be saved: the reply batch has closed AND every conversation it made us
// fetch has arrived. The watermark is in the SERVER's clock — the target
// times it sent — so no allowance for skew between us and it is needed.
type targetsRound struct {
	closed bool // the draft/chathistory-targets batch has ended
	// maxDone is the newest target time among targets dealt with: ones we
	// already hold, ones that need nothing (channels, ourselves), and
	// discoveries whose page has arrived.
	maxDone int64
	// minOpen is the oldest target time among targets NOT dealt with — a
	// discovery that could not be queued or was over the bound; 0 if none.
	// The watermark must stay below it, or that conversation would fall
	// out of every later window without ever having been fetched.
	minOpen int64
	// fetching holds discoveries in flight: folded target -> its time.
	fetching map[string]int64
	started  int // discoveries started this round
	// seen counts the targets the reply listed: a full page means the
	// window may hold more (see finishTargetsRound).
	seen int
	// reopened lists purged conversations that were fetched again this
	// round (something was said after the purge): their cutoffs are spent.
	reopened []string
	// purged is the snapshot of purge cutoffs taken when the round began:
	// folded query name -> time of its last message when the user purged it
	// (see notePurged).
	purged map[string]int64
}

// histStateLocked returns the network's bookkeeping, creating it. Caller
// holds h.mu.
func (h *Hub) histStateLocked(network string) *histSync {
	hs := h.histSync[network]
	if hs == nil {
		hs = &histSync{
			pending:    make(map[string][]pendingHist),
			beforeBusy: make(map[string]time.Time),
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

// expectHistory records an outstanding request; unexpectHistory takes it
// back when the send failed. Both bound the bookkeeping: expectHistory
// reports false for a target or FIFO over the cap, and the request is then
// not sent at all — a reply we could not attribute is worse than no request.
func (h *Hub) expectHistory(network, folded string, kind histKind) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	hs := h.histStateLocked(network)
	q, known := hs.pending[folded]
	q = dropLostRequests(q, time.Now())
	if (!known && len(hs.pending) >= maxBackfillTargets) || len(q) >= maxPendingPerTarget {
		return false
	}
	hs.pending[folded] = append(q, pendingHist{kind: kind, at: time.Now()})
	return true
}

// dropLostRequests removes the leading requests that have waited longer
// than histReplyTTL: their replies are not coming.
func dropLostRequests(q []pendingHist, now time.Time) []pendingHist {
	for len(q) > 0 && now.Sub(q[0].at) > histReplyTTL {
		q = q[1:]
	}
	return q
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
		if q[i].kind == kind {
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

// claimHistory pops the oldest outstanding request for a target: the one
// the reply now starting belongs to. Nothing outstanding (or nothing that
// has not been waiting too long to be believed) means a batch we did not
// ask for (histUnasked).
func (h *Hub) claimHistory(network, folded string) histKind {
	kind, _ := h.claimHistoryFor(network, folded)
	return kind
}

// claimHistoryFor is claimHistory, also returning the name the request's
// channel has taken since the request was sent ("" when it kept its name,
// and for a batch nobody asked for).
func (h *Hub) claimHistoryFor(network, folded string) (histKind, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	hs := h.histSync[network]
	if hs == nil {
		return histUnasked, ""
	}
	q := dropLostRequests(hs.pending[folded], time.Now())
	if len(q) == 0 {
		delete(hs.pending, folded)
		return histUnasked, ""
	}
	kind, to := q[0].kind, q[0].to
	if len(q) == 1 {
		delete(hs.pending, folded)
	} else {
		hs.pending[folded] = q[1:]
	}
	return kind, to
}

// claimHistoryOf pops the oldest outstanding request for a target whose
// kind is one of kinds, leaving the others in place.
func (h *Hub) claimHistoryOf(network, folded string, kinds []histKind) (kind histKind, to string, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	hs := h.histSync[network]
	if hs == nil {
		return 0, "", false
	}
	q := dropLostRequests(hs.pending[folded], time.Now())
	for i, p := range q {
		if slices.Contains(kinds, p.kind) {
			q = slices.Delete(slices.Clone(q), i, i+1)
			if len(q) == 0 {
				delete(hs.pending, folded)
			} else {
				hs.pending[folded] = q
			}
			return p.kind, p.to, true
		}
	}
	return 0, "", false
}

// maxHistoryTargetBytes is the longest target history is asked for: the
// store's limit on a buffer name (maxStoredFieldBytes there).
const maxHistoryTargetBytes = 512

// capChatHistory is the capability history requests depend on.
const capChatHistory = "draft/chathistory"

// sendHistory records a request's kind and enqueues it as ONE step, so the
// FIFO order is the wire order whichever goroutine sends. It reports whether
// the request went out; if not, nothing stays recorded.
func (h *Hub) sendHistory(c Conn, target string, kind histKind, send func() bool) bool {
	// No buffer has a name this long (the store keeps at most this much of
	// one), so there is nowhere the reply could go.
	if len(target) > maxHistoryTargetBytes {
		return false
	}
	folded := c.Fold(target)
	h.histSendMu.Lock()
	defer h.histSendMu.Unlock()
	if !h.expectHistory(c.Name(), folded, kind) {
		return false
	}
	if !send() {
		h.unexpectHistory(c.Name(), folded, kind)
		return false
	}
	return true
}

// requestAfter resumes target after the given point; requestLatest fetches
// the newest page of a channel we hold nothing of.
func (h *Hub) requestAfter(c Conn, target string, since irc.HistoryAnchor) {
	h.sendHistory(c, target, histAfter, func() bool { return c.RequestChatHistory(target, since) })
}

func (h *Hub) requestLatest(c Conn, target string) {
	h.sendHistory(c, target, histLatest, func() bool { return c.RequestHistoryLatest(target) })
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

// targetsSettingKey is where a network's TARGETS watermark is kept: a
// server-clock time (unix ms) up to which every conversation the server
// listed has been dealt with.
func targetsSettingKey(network string) string {
	return store.ChatHistoryTargetsPrefix + network
}

func (h *Hub) targetsWatermark(ctx context.Context, network string) int64 {
	v, err := h.store.Setting(ctx, targetsSettingKey(network))
	if err != nil || v == "" {
		return 0
	}
	ms, perr := strconv.ParseInt(v, 10, 64)
	if perr != nil || ms < 0 {
		return 0
	}
	return ms
}

// raiseTargetsWatermark moves the watermark forward to ms; it never moves
// it back.
func (h *Hub) raiseTargetsWatermark(ctx context.Context, network string, ms int64) {
	if ms <= 0 || ms <= h.targetsWatermark(ctx, network) {
		return
	}
	if err := h.store.SetSetting(ctx, targetsSettingKey(network), strconv.FormatInt(ms, 10)); err != nil {
		log.Printf("irc[%s]: saving the chathistory TARGETS watermark: %v", network, err)
	}
}

// purgedSettingKey is where a network's purge cutoffs are kept: a JSON
// object of folded query name -> unix ms.
func purgedSettingKey(network string) string { return store.ChatHistoryPurgedPrefix + network }

// maxPurgeCutoffs bounds the cutoffs kept per network; the oldest go first.
const maxPurgeCutoffs = 256

// purgeCutoff returns the time of the newest stored message of a query
// buffer about to be closed with purge (0 otherwise: channels, the server
// buffer, an archive).
func (h *Hub) purgeCutoff(ctx context.Context, network, buffer string, purge bool, fold func(string) string) int64 {
	if !purge || isServerBuffer(buffer) {
		return 0
	}
	if c := h.network(network); c != nil && c.IsChannel(buffer) {
		return 0
	}
	return h.lastStored(ctx, network, h.store.CanonicalBuffer(ctx, network, buffer, fold)).Ms
}

func (h *Hub) loadPurged(ctx context.Context, network string) map[string]int64 {
	out := make(map[string]int64)
	if v, err := h.store.Setting(ctx, purgedSettingKey(network)); err == nil && v != "" {
		_ = json.Unmarshal([]byte(v), &out)
	}
	return out
}

func (h *Hub) savePurged(ctx context.Context, network string, cutoffs map[string]int64) {
	for len(cutoffs) > maxPurgeCutoffs {
		oldest, at := "", int64(0)
		for k, v := range cutoffs {
			if oldest == "" || v < at {
				oldest, at = k, v
			}
		}
		delete(cutoffs, oldest)
	}
	raw, err := json.Marshal(cutoffs)
	if err == nil {
		err = h.store.SetSetting(ctx, purgedSettingKey(network), string(raw))
	}
	if err != nil {
		log.Printf("irc[%s]: saving chathistory purge cutoffs: %v", network, err)
	}
}

// notePurged records that the user purged a query whose last message was at
// ms: the next TARGETS reply will still list that conversation — its buffer
// is gone — and must not re-open it unless something was said AFTER ms.
// This is a cutoff for that ONE conversation. It deliberately does not
// touch the network-wide watermark: a message we received live says
// nothing about conversations from an earlier offline period whose
// discovery is still outstanding or failed.
func (h *Hub) notePurged(ctx context.Context, network, folded string, ms int64) {
	if ms <= 0 {
		return
	}
	h.histSendMu.Lock()
	defer h.histSendMu.Unlock()
	cutoffs := h.loadPurged(ctx, network)
	if ms > cutoffs[folded] {
		cutoffs[folded] = ms
		h.savePurged(ctx, network, cutoffs)
	}
	// A round already under way works from its own snapshot: keep it in step.
	h.mu.Lock()
	if hs := h.histSync[network]; hs != nil && hs.targets != nil {
		hs.targets.purged[folded] = max(hs.targets.purged[folded], ms)
	}
	h.mu.Unlock()
}

// prunePurged drops the cutoffs of conversations that were re-opened this
// round (fetched again from their cutoff: the buffer exists once more, so
// the cutoff has done its job). A cutoff is NOT dropped just because the
// discovery watermark has moved past it: the watermark only keeps old
// TARGETS entries out, and when that correspondent writes again the
// conversation is listed anew — without its cutoff it would be fetched with
// LATEST and the purged messages would come back. The set is bounded by
// maxPurgeCutoffs instead (savePurged, oldest out first).
func (h *Hub) prunePurged(ctx context.Context, network string, reopened []string) {
	if len(reopened) == 0 {
		return
	}
	h.histSendMu.Lock()
	defer h.histSendMu.Unlock()
	cutoffs := h.loadPurged(ctx, network)
	changed := false
	for _, k := range reopened {
		if _, ok := cutoffs[k]; ok {
			delete(cutoffs, k)
			changed = true
		}
	}
	if changed {
		h.savePurged(ctx, network, cutoffs)
	}
}

// requestTargets asks, once per registration, which targets have history
// newer than the watermark — conversations we hold no buffer for, such as a
// direct message from someone new while we were away. The window's end is
// set generously in OUR clock (a selector is required); the watermark that
// comes out of it is taken from the server's own target times.
func (h *Hub) requestTargets(ctx context.Context, c Conn) {
	if !c.CapEnabled(capChatHistory) {
		return
	}
	now := time.Now()
	from := h.targetsWatermark(ctx, c.Name())
	if from == 0 || from > now.Add(serverTimeSkew).UnixMilli() {
		from = now.Add(-targetsLookback).UnixMilli()
	} else {
		// One millisecond back: the TARGETS bounds are exclusive, and the
		// watermark is the time of the last target dealt with. Another
		// target sharing that millisecond — cut off by a page boundary —
		// would be skipped by this request and every later one. Asking from
		// just below lists the boundary again; what was dealt with is known
		// by now and costs nothing.
		from--
	}
	h.histSendMu.Lock()
	defer h.histSendMu.Unlock()
	purged := h.loadPurged(ctx, c.Name())
	h.mu.Lock()
	hs := h.histStateLocked(c.Name())
	hs.targets = &targetsRound{fetching: make(map[string]int64), purged: purged}
	h.mu.Unlock()
	if !c.RequestHistoryTargets(from, now.Add(serverTimeSkew).UnixMilli()) {
		h.mu.Lock()
		hs.targets = nil
		h.mu.Unlock()
	}
}

// onHistoryTarget handles one "CHATHISTORY TARGETS <name> <time>" line.
// Most targets need nothing: channels resume on their JOIN, a conversation
// we hold was resumed by backfill, our own nick is not a conversation. A
// correspondent we hold no buffer for is a discovery: its latest page is
// fetched, which creates the query buffer through the ordinary replay path.
func (h *Hub) onHistoryTarget(ctx context.Context, c Conn, ev irc.Event) {
	if ev.Msg.Param(0) != "TARGETS" {
		return
	}
	t, err := time.Parse(time.RFC3339Nano, ev.Msg.Param(2))
	if err != nil {
		return // no usable time: it can neither be fetched for nor counted
	}
	ms := t.UnixMilli()
	h.mu.Lock()
	if hs := h.histSync[ev.Network]; hs != nil && hs.targets != nil {
		hs.targets.seen++
	}
	h.mu.Unlock()
	name := clampDetach(ev.Msg.Param(1))
	if !plainNick(name) || c.IsChannel(name) || isServerBuffer(name) || c.Fold(name) == c.Fold(c.Nick()) {
		h.noteTarget(ev.Network, ms, true) // nothing to fetch for it
		return
	}
	_, known, ferr := h.store.FindBuffer(ctx, ev.Network, name, c.Fold)
	if ferr != nil {
		// We could not tell whether we hold it. That is not "dealt with":
		// the watermark stays below it and the next round asks again.
		h.noteTarget(ev.Network, ms, false)
		return
	}
	if known {
		h.noteTarget(ev.Network, ms, true) // resumed by backfill
		return
	}
	folded := c.Fold(name)
	h.mu.Lock()
	round := h.histStateLocked(ev.Network).targets
	var cutoff int64
	if round != nil {
		cutoff = round.purged[folded]
	}
	dismissed := round != nil && ms <= cutoff
	room := round != nil && !dismissed && round.started < maxTargetDiscoveries
	if room {
		round.started++
		round.fetching[folded] = ms
	}
	h.mu.Unlock()
	if round == nil {
		return // a targets batch we did not ask for
	}
	if dismissed {
		// The user purged this conversation and nothing was said since.
		h.noteTarget(ev.Network, ms, true)
		return
	}
	if room && h.discover(c, name, cutoff) {
		return
	}
	// Over the bound, or it could not be queued: not fetched, so the
	// watermark has to stay below it.
	h.mu.Lock()
	delete(round.fetching, folded)
	h.mu.Unlock()
	h.noteTarget(ev.Network, ms, false)
}

// discover requests the history of a conversation TARGETS listed and we
// hold no buffer for: its latest page — or, for one the user purged
// (cutoff > 0), only what was said after the purge. An unqualified LATEST
// there would bring the purged messages straight back.
func (h *Hub) discover(c Conn, name string, cutoff int64) bool {
	if cutoff > 0 {
		return h.sendHistory(c, name, histReopen, func() bool { return c.RequestChatHistory(name, irc.HistoryAnchor{Ms: cutoff}) })
	}
	return h.sendHistory(c, name, histDiscover, func() bool { return c.RequestHistoryLatest(name) })
}

// noteTarget records a target of the current round as dealt with (done) or
// as left open.
func (h *Hub) noteTarget(network string, ms int64, done bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	hs := h.histSync[network]
	if hs == nil || hs.targets == nil {
		return
	}
	round := hs.targets
	if done {
		round.maxDone = max(round.maxDone, ms)
	} else if round.minOpen == 0 || ms < round.minOpen {
		round.minOpen = ms
	}
}

// plainNick reports whether a server-supplied TARGETS name is safe to use
// as a nickname parameter and buffer name: non-empty, bounded, and free of
// separators, mask characters and framing bytes.
func plainNick(name string) bool {
	return name != "" && len(name) <= 64 && !strings.ContainsAny(name, " ,*?!@\r\n\x00")
}

// resolveDiscovery closes out one discovery. fetched says whether the
// conversation is dealt with — its page arrived, or the server permanently
// refused the target — as opposed to a retrieval error, after which it is
// left OPEN so the watermark stays below it and a later round retries. It
// saves the watermark if that completes the round.
func (h *Hub) resolveDiscovery(ctx context.Context, c Conn, target string, fetched bool) {
	folded := c.Fold(target)
	// A purge cutoff is spent only when the conversation really is back —
	// its buffer exists again. A reopen that stored nothing (an empty page,
	// a refused target) leaves the cutoff standing: without it the next
	// discovery would fetch LATEST and restore what was purged.
	recreated := false
	if fetched {
		_, recreated, _ = h.store.FindBuffer(ctx, c.Name(), target, c.Fold)
	}
	h.mu.Lock()
	hs := h.histSync[c.Name()]
	if hs == nil || hs.targets == nil {
		h.mu.Unlock()
		return
	}
	round := hs.targets
	if ms, ok := round.fetching[folded]; ok {
		delete(round.fetching, folded)
		if fetched {
			round.maxDone = max(round.maxDone, ms)
			if recreated {
				round.reopened = append(round.reopened, folded)
			}
		} else if round.minOpen == 0 || ms < round.minOpen {
			round.minOpen = ms
		}
	}
	h.mu.Unlock()
	h.finishTargetsRound(ctx, c)
}

// fetchDiscoveredMarker asks for the shared read position of a conversation
// a discovery has just stored. The buffer did not exist when backfill asked
// for the query markers, and another client of the account may have read
// the conversation already; the reply flows through applyUpstreamMarker.
// Nothing is asked when the discovery stored nothing (an empty page, lines
// all dropped): there is no buffer to mark.
func (h *Hub) fetchDiscoveredMarker(ctx context.Context, c Conn, target string) {
	if !c.CapEnabled("draft/read-marker") {
		return
	}
	if _, known, err := h.store.FindBuffer(ctx, c.Name(), target, c.Fold); err != nil || !known {
		return
	}
	_ = c.Send(&ircv4.Message{Command: "MARKREAD", Params: []string{target}})
}

// finishTargets notes that the draft/chathistory-targets batch has ended.
func (h *Hub) finishTargets(ctx context.Context, c Conn) {
	h.mu.Lock()
	if hs := h.histSync[c.Name()]; hs != nil && hs.targets != nil {
		hs.targets.closed = true
	}
	h.mu.Unlock()
	h.finishTargetsRound(ctx, c)
}

// finishTargetsRound saves the watermark once the round is complete: the
// reply has ended and no discovery is still in flight. Until then nothing is
// saved — if the connection drops first, the next registration asks for the
// same window again, and what did arrive is then simply a buffer we hold.
//
// The watermark is the newest target time dealt with, kept below any target
// that was not (see targetsRound.minOpen). A reply cut short at the limit
// loses nothing by this: the selection has "the same semantics as BETWEEN",
// counted from the first selector — our watermark — onward, so what did not
// fit is newer than everything that did, and stays inside the next window.
func (h *Hub) finishTargetsRound(ctx context.Context, c Conn) {
	h.mu.Lock()
	hs := h.histSync[c.Name()]
	if hs == nil || hs.targets == nil || !hs.targets.closed || len(hs.targets.fetching) > 0 {
		h.mu.Unlock()
		return
	}
	round := hs.targets
	hs.targets = nil
	hs.targetsRounds++
	rounds := hs.targetsRounds
	h.mu.Unlock()
	until := round.maxDone
	if round.minOpen > 0 && round.minOpen-1 < until {
		until = round.minOpen - 1
	}
	before := h.targetsWatermark(ctx, c.Name())
	h.raiseTargetsWatermark(ctx, c.Name(), until)
	h.prunePurged(ctx, c.Name(), round.reopened)
	// A full page: the window may hold more targets. Ask again from the new
	// watermark — but only if this round moved it (else the same page would
	// come back) and within the bound.
	if round.seen < c.HistoryPageSize() || rounds >= maxTargetsRounds {
		return
	}
	if h.targetsWatermark(ctx, c.Name()) > before {
		h.requestTargets(ctx, c)
		return
	}
	// A full page that moved nothing: more targets share one millisecond
	// than a page holds, or the server repeats itself. The checkpoint stays
	// where it is, so nothing is skipped — but this round did not finish.
	log.Printf("irc[%s]: chathistory TARGETS: a full page made no progress; discovery is incomplete until the next connection", c.Name())
}

// upstreamOlder reports, for a buffer whose LOCAL history is exhausted,
// whether the server may hold older messages (more) and whether a fetch for
// them is in flight (pending).
func (h *Hub) upstreamOlder(network, buffer string) (more, pending bool) {
	c := h.network(network)
	if c == nil || isServerBuffer(buffer) || !c.CapEnabled(capChatHistory) {
		return false, false
	}
	key := c.Fold(buffer)
	h.mu.Lock()
	defer h.mu.Unlock()
	hs := h.histSync[network]
	if hs == nil {
		return true, false
	}
	since, busy := hs.beforeBusy[key]
	return !hs.beforeDone[key], busy && time.Since(since) < beforeBusyTTL
}

// Outcomes of fetchOlder.
const (
	olderRequested   = iota // a BEFORE went out (or one is in flight)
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
	if c == nil || isServerBuffer(buffer) || !c.CapEnabled(capChatHistory) {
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
	since, busy := hs.beforeBusy[key]
	switch {
	case hs.beforeDone[key]:
		h.mu.Unlock()
		return olderExhausted
	case busy && time.Since(since) < beforeBusyTTL:
		h.mu.Unlock()
		return olderRequested
	case !busy && len(hs.beforeBusy) >= maxBackfillTargets:
		h.mu.Unlock()
		return olderSendFailed
	}
	hs.beforeBusy[key] = time.Now()
	h.mu.Unlock()
	// If an earlier BEFORE outlived beforeBusyTTL unanswered, its place in
	// the FIFO is KEPT: its reply may still come, and must then be taken for
	// what it is rather than shift every later reply onto the wrong request.
	// It gives the place up only when histReplyTTL presumes it lost; a reply
	// that turns up after that is histUnasked — stored, never paged from.
	if !h.sendHistory(c, buffer, histBefore, func() bool {
		return c.RequestHistoryBefore(buffer, storedAnchor(oldest[0]))
	}) {
		h.mu.Lock()
		delete(hs.beforeBusy, key)
		h.mu.Unlock()
		return olderSendFailed
	}
	return olderRequested
}

// finishBefore closes out a BEFORE: it tells clients how many older
// messages arrived and whether asking again can yield more. exhausted — an
// empty or end-tagged page, or the server permanently refusing the target —
// marks the target as having nothing older for the rest of the connection;
// a retrieval error is not that, and leaves the offer standing.
func (h *Hub) finishBefore(ctx context.Context, c Conn, target string, count int, exhausted bool) {
	key := c.Fold(target)
	h.mu.Lock()
	hs := h.histStateLocked(c.Name())
	delete(hs.beforeBusy, key)
	if exhausted && len(hs.beforeDone) < maxBackfillTargets {
		hs.beforeDone[key] = true
	}
	h.mu.Unlock()
	h.broadcast(envelope("history_older", 0, HistoryOlderData{
		Network: c.Name(),
		Buffer:  h.store.CanonicalBuffer(ctx, c.Name(), target, c.Fold),
		Count:   count,
		More:    !exhausted,
	}))
}

// historyFailed pairs a FAIL CHATHISTORY with the request it answers. The
// codes that concern one target carry it after the subcommand ("FAIL
// CHATHISTORY INVALID_TARGET <subcommand> <target> :…"); the request is
// popped like a reply batch would.
//
// What it means for the request depends on the code. INVALID_TARGET ("the
// target does not exist or the client does not have permissions to query
// it") is final: a BEFORE has nothing older to offer, and a discovery is
// dealt with. MESSAGE_ERROR ("no message history can be returned due to an
// error") and INVALID_MSGREFTYPE are not: the BEFORE may be tried again,
// and the discovery stays open so the TARGETS watermark does not pass a
// conversation that was never fetched.
//
// A FAIL that names no target cannot be attributed; a BEFORE it answers is
// recovered by beforeBusyTTL.
func (h *Hub) historyFailed(ctx context.Context, c Conn, ev irc.Event) {
	final := false
	switch ev.Msg.Param(1) {
	case "INVALID_TARGET":
		final = true
	case "MESSAGE_ERROR", "INVALID_MSGREFTYPE":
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
	// The FAIL names the subcommand it answers: take the oldest pending
	// request OF THAT KIND, not simply the oldest. With a BEFORE whose reply
	// went missing still queued, a failed AFTER would otherwise finish the
	// BEFORE and stay pending itself. A failure matching nothing we are
	// waiting for is left alone.
	var kinds []histKind
	switch ev.Msg.Param(2) {
	case "BEFORE":
		kinds = []histKind{histBefore}
	case "AFTER":
		kinds = []histKind{histAfter, histReopen}
	case "LATEST":
		kinds = []histKind{histLatest, histDiscover}
	default:
		return
	}
	kind, to, ok := h.claimHistoryOf(ev.Network, c.Fold(target), kinds)
	if !ok {
		return
	}
	if to != "" {
		// The channel was renamed after this request was sent, and the
		// failure is about a name it no longer has. The request is over;
		// nothing is concluded about the channel's history.
		target, final = to, false
	}
	switch kind {
	case histBefore:
		h.finishBefore(ctx, c, target, 0, final)
	case histDiscover, histReopen:
		h.resolveDiscovery(ctx, c, target, final)
	}
}
