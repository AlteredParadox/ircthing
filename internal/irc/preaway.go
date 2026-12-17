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
	"sync"
	"time"

	ircv4 "gopkg.in/irc.v4"
)

// draft/pre-away (https://ircv3.net/specs/extensions/pre-away, work in
// progress, fetched 2026-12-17).
//
// We are exactly the kind of client the extension is for: always connected,
// whether or not a person is looking. With the capability negotiated,
//
//   - "servers MUST accept the AWAY command before connection registration
//     has completed", and
//   - "AWAY *" means "the user is not present for an unspecified reason".
//
// So while nobody is attached (Config.Unattended) the connection is marked
// "AWAY *" — before CAP END when we connect unattended (handshake.capEnd),
// and whenever attendance changes afterwards (SyncPresence) — and marked
// present again ("AWAY" with no parameters) when somebody comes back.
//
// Only on servers that offer the capability: without it "*" is just an odd
// away message shown to everyone. And never against the user's own choice:
// an away message they set themselves stays until they clear it.

// awayState is what we know about our own away status on the current
// connection. Guarded by Manager.awayMu.
type awayState struct {
	auto   bool // an "AWAY *" of ours is in effect
	manual bool // the user set an away message themselves
	// replies are the times of automatic AWAY commands whose 305/306 answer
	// is still expected; those answers are not shown (see autoAwayReply).
	replies []time.Time
}

// autoAwayReplyWindow is how long the answer to an automatic AWAY is
// expected. A server that never answers (it need not before registration)
// then stops costing the user the reply to a command of their own.
const autoAwayReplyWindow = 30 * time.Second

// maxAutoAwayReplies bounds the expected answers kept.
const maxAutoAwayReplies = 8

type awayTracker struct {
	mu sync.Mutex
	st awayState
	// retrying: a SyncPresence that found the send queue full is scheduled
	// to run again (see retryPresence). Not part of st — the timer outlives
	// a connection, and there is only ever one.
	retrying bool
}

// presenceRetry is how soon a reconciliation that found the send queue full
// is tried again. A variable so that tests need not wait for it.
var presenceRetry = 5 * time.Second

// retryPresence is the second go of a SyncPresence that had no room to
// queue its command. It starts from scratch — attendance, the status we
// hold and the user's own away message are all read again under sendMu —
// and reschedules itself if the queue is still full.
func (m *Manager) retryPresence() {
	m.away.mu.Lock()
	m.away.retrying = false
	m.away.mu.Unlock()
	m.SyncPresence()
}

func (m *Manager) unattended() bool {
	return m.cfg.Unattended != nil && m.cfg.Unattended()
}

// capEnd closes capability negotiation. With draft/pre-away acknowledged
// and nobody attached, "AWAY *" goes first: the spec has the server accept
// it before registration completes, so we are never seen as present in
// between.
func (h *handshake) capEnd(out []*ircv4.Message) []*ircv4.Message {
	if h.enabled["draft/pre-away"] && h.cfg.Unattended != nil && h.cfg.Unattended() {
		out = append(out, newMsg("AWAY", "*"))
		h.sentAway = true
	}
	return append(out, newMsg("CAP", "END"))
}

// resetAway forgets the previous connection's away status: the server has.
func (m *Manager) resetAway() {
	m.away.mu.Lock()
	m.away.st = awayState{}
	m.away.mu.Unlock()
}

// noteAway records an AWAY command of ours going out. auto says it was
// ours (pre-away); otherwise it is the user's own and theirs to keep.
func (m *Manager) noteAway(msg *ircv4.Message, auto bool) {
	set := len(msg.Params) > 0 && msg.Params[0] != ""
	m.away.mu.Lock()
	defer m.away.mu.Unlock()
	if !auto {
		// "AWAY :reason" is the user's; a bare "AWAY" marks them present
		// and hands the status back to us.
		m.away.st.manual = set
		m.away.st.auto = false
		return
	}
	m.away.st.auto = set
	now := time.Now()
	kept := m.away.st.replies[:0]
	for _, at := range m.away.st.replies {
		if now.Sub(at) <= autoAwayReplyWindow {
			kept = append(kept, at)
		}
	}
	if len(kept) < maxAutoAwayReplies {
		kept = append(kept, now)
	}
	m.away.st.replies = kept
}

// autoAwayReply reports whether a line is the server's answer (305
// RPL_UNAWAY / 306 RPL_NOWAWAY) to an AWAY we sent on our own, and uses that
// expectation up. Such an answer is not shown: the user did nothing, and
// "You have been marked as being away" in the server buffer every time the
// last tab closes is noise.
func (m *Manager) autoAwayReply(in *ircv4.Message) bool {
	if in.Command != "305" && in.Command != "306" {
		return false
	}
	now := time.Now()
	m.away.mu.Lock()
	defer m.away.mu.Unlock()
	for len(m.away.st.replies) > 0 && now.Sub(m.away.st.replies[0]) > autoAwayReplyWindow {
		m.away.st.replies = m.away.st.replies[1:]
	}
	if len(m.away.st.replies) == 0 {
		return false
	}
	m.away.st.replies = m.away.st.replies[1:]
	return true
}

// SyncPresence brings our away status in line with Config.Unattended:
// "AWAY *" when nobody is attached, "AWAY" when somebody is. The hub calls
// it when attendance changes; the manager calls it once registered. It does
// nothing without the capability, while disconnected, when the status is
// already right, or while the user's own away message stands. When the
// send queue is full the command is not queued and the reconciliation is
// tried again shortly (retryPresence): nothing else would call once the
// queue has drained, and attendance may not change again for hours.
//
// Everything happens under sendMu — reading attendance, checking the
// status we hold, queueing the command and recording it — the lock every
// other enqueue takes too. So two reconciliations cannot interleave (a
// stale "nobody here" queued after the browser that came back was
// processed), and the user's own AWAY cannot slip in between the check and
// our command and then be overwritten by it.
func (m *Manager) SyncPresence() {
	m.sendMu.Lock()
	defer m.sendMu.Unlock()
	if !m.registered.Load() || !m.CapEnabled("draft/pre-away") {
		return
	}
	want := m.unattended()
	m.away.mu.Lock()
	skip := m.away.st.manual || m.away.st.auto == want
	m.away.mu.Unlock()
	if skip {
		return
	}
	if len(m.out) == cap(m.out) {
		m.away.mu.Lock()
		if !m.away.retrying {
			m.away.retrying = true
			time.AfterFunc(presenceRetry, m.retryPresence)
		}
		m.away.mu.Unlock()
		return
	}
	msg := newMsg("AWAY")
	if want {
		msg = newMsg("AWAY", "*")
	}
	m.out <- msg
	m.noteAway(msg, true)
}
