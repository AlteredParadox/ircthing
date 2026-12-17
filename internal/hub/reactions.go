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
	"strings"
	"time"

	"ircthing/internal/irc"
	"ircthing/internal/store"

	ircv4 "gopkg.in/irc.v4"
)

// Reactions: the +draft/react and +draft/unreact client tags
// (https://ircv3.net/specs/client-tags/react, work in progress, fetched
// 2026-12-17). "+draft/react=<reaction>" on a TAGMSG — or on a PRIVMSG with
// a body — together with "+reply=<msgid>" attaches a reaction to that
// message; "+draft/unreact" withdraws it. The spec's final names are the
// unprefixed ones, which it forbids until then ("MUST NOT use the
// unprefixed +react or +unreact tag names"), so only the draft names are
// read and sent.
//
// A reaction is stored as state on its parent (store.SetReaction), not as a
// line of scrollback, and announced to clients as a "reaction" push.

const (
	reactTag   = "+draft/react"
	unreactTag = "+draft/unreact"
)

// applyReaction records the reaction a message carries, if it carries one.
// Live changes are pushed; a replayed one (chathistory with event-playback)
// is only stored — the batch's history_changed makes clients refetch.
func (h *Hub) applyReaction(ctx context.Context, c Conn, ev irc.Event, replay bool, batch *histBatch) {
	m := ev.Msg
	react, unreact := m.Tags[reactTag], m.Tags[unreactTag]
	// "The +draft/react and +draft/unreact tags MUST NOT both be attached to
	// a single message": such a message says nothing we can act on.
	if (react == "") == (unreact == "") || m.Prefix == nil || m.Prefix.Name == "" {
		return
	}
	parent := clientTag(m, replyTagNames) // "MUST be used in conjunction with the +reply client tag"
	if parent == "" {
		return
	}
	value, add := react, true
	if unreact != "" {
		value, add = unreact, false
	}
	if !store.ValidReaction(value) {
		return
	}
	// A reaction lives in the buffer its message would: route it exactly
	// like a PRIVMSG with the same source and target.
	asMsg := *m
	asMsg.Command = "PRIVMSG"
	routed := ev
	routed.Msg = &asMsg
	target, ok := persistBuffer(routed, c, replay, batch, h.queryOpenFn(ctx, ev.Network, c))
	if !ok {
		return
	}
	if !replay {
		// A live change and its push are one observable mutation, like a
		// live append (persistEvent): were another writer — a browser's own
		// reaction on a network without echo-message — to store and
		// publish in between, the pushes would go out in the opposite
		// order to the stored changes and leave every browser showing the
		// older state.
		h.bufferMutationMu.Lock()
		defer h.bufferMutationMu.Unlock()
	}
	buffer := h.store.CanonicalBuffer(ctx, ev.Network, target, c.Fold)
	changed, err := h.store.SetReactionFolded(ctx, ev.Network, buffer, parent, m.Prefix.Name, value, messageTime(ev), add, c.Fold)
	if err != nil {
		h.errLog.persist.printf("irc[%s]: store reaction in %q: %v", ev.Network, buffer, err)
		return
	}
	if changed && !replay {
		h.broadcast(envelope("reaction", 0, ReactionPush{
			Network: ev.Network, Buffer: buffer, MsgID: clampDetach(parent),
			Nick: clampDetach(m.Prefix.Name), Reaction: strings.Clone(value), Removed: !add,
			Casemapping: casemappingOf(c.Fold),
		}))
	}
}

// reactionsFor looks up the reactions of a batch of messages about to be
// built into a history page, with one query. A lookup error only costs the
// page its reactions.
func (h *Hub) reactionsFor(ctx context.Context, network, buffer string, msgs []store.Message) map[string][]store.Reaction {
	ids := make([]string, 0, len(msgs))
	for _, m := range msgs {
		if m.MsgID != "" && !m.Redacted {
			ids = append(ids, m.MsgID)
		}
	}
	found, err := h.store.ReactionsFor(ctx, network, buffer, ids)
	if err != nil {
		return nil
	}
	return found
}

// handleReact sends our reaction (or its withdrawal) to a message as a
// TAGMSG. With echo-message the server reflects it and the ordinary event
// path records and announces it; without, it is recorded here so this and
// every other device see it.
func (s *Session) handleReact(ctx context.Context, env Envelope) {
	var d ReactReq
	if err := json.Unmarshal(env.Data, &d); err != nil {
		s.push(errEnvelope(env.Seq, "bad_request", "malformed react data"))
		return
	}
	if d.Network == "" || d.Buffer == "" || isServerBuffer(d.Buffer) || d.MsgID == "" ||
		len(d.MsgID) > maxReplyMsgID || strings.ContainsAny(d.MsgID, " \r\n\x00") || !store.ValidReaction(d.Reaction) {
		s.push(errEnvelope(env.Seq, "bad_request", "react needs network, buffer, msgid and a reaction"))
		return
	}
	conn, ok := s.conn(env.Seq, d.Network)
	if !ok {
		return
	}
	tag := reactTag
	if d.Remove {
		tag = unreactTag
	}
	// The tags are named without their "+" in CLIENTTAGDENY.
	if !conn.CapEnabled("message-tags") || !conn.ClientTagAllowed("reply") || !conn.ClientTagAllowed(tag[1:]) {
		s.push(errEnvelope(env.Seq, "unsupported", "this server does not carry reactions"))
		return
	}
	msg := &ircv4.Message{
		Tags:    ircv4.Tags{"+reply": d.MsgID, tag: d.Reaction},
		Command: "TAGMSG",
		Params:  []string{d.Buffer},
	}
	if err := conn.Send(msg); err != nil {
		s.push(errEnvelope(env.Seq, "send_failed", err.Error()))
		return
	}
	if !conn.CapEnabled("echo-message") {
		s.hub.recordOwnReaction(ctx, conn, d)
	}
	s.push(envelope("ok", env.Seq, nil))
}

// recordOwnReaction stores and announces a reaction of ours that the server
// will not echo back. The change and its push are one observable mutation
// (see applyReaction): two sessions toggling at once must publish in the
// order they stored. The time is taken inside the lock for the same reason
// — the store keeps the newest change, and "newest" has to mean "last in".
func (h *Hub) recordOwnReaction(ctx context.Context, conn Conn, d ReactReq) {
	h.bufferMutationMu.Lock()
	defer h.bufferMutationMu.Unlock()
	buffer := h.store.CanonicalBuffer(ctx, d.Network, d.Buffer, conn.Fold)
	changed, err := h.store.SetReactionFolded(ctx, d.Network, buffer, d.MsgID, conn.Nick(), d.Reaction, time.Now(), !d.Remove, conn.Fold)
	if err != nil || !changed {
		return
	}
	h.broadcast(envelope("reaction", 0, ReactionPush{
		Network: d.Network, Buffer: buffer, MsgID: d.MsgID, Nick: conn.Nick(), Reaction: d.Reaction, Removed: d.Remove,
		Casemapping: casemappingOf(conn.Fold),
	}))
}

// casemappingOf names a connection's casemapping from how it folds: the
// three mappings differ exactly in whether "[" folds to "{" (not in ascii)
// and whether "~" folds to "^" (not in rfc1459-strict). The browser is told
// the name so that it compares nicks as the network does.
func casemappingOf(fold func(string) string) string {
	switch {
	case fold("[") != "{":
		return "ascii"
	case fold("~") != "^":
		return "rfc1459-strict"
	}
	return "rfc1459"
}
