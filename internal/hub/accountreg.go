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
	"errors"
	"strconv"
	"strings"

	"ircthing/internal/irc"

	ircv4 "gopkg.in/irc.v4"
)

// draft/account-registration (https://ircv3.net/specs/extensions/
// account-registration, work in progress, fetched 2026-12-17): registering a
// services account with a command instead of a conversation with NickServ.
//
//	REGISTER {<account> | "*"} {<email> | "*"} <password>
//	VERIFY {<account> | "*"} <code>
//
// answered by "REGISTER SUCCESS|VERIFICATION_REQUIRED <account> <message>",
// "VERIFY SUCCESS <account> <message>" or "FAIL REGISTER|VERIFY <code> …".
//
// The browser's "Register account" dialog (in the network form) drives it:
// the request goes out on the network's live connection and the answer is
// pushed to clients as "account_registration". On success the dialog fills
// the form's SASL fields, so the account is used from the next connect on.
// Only registration on an established connection is offered — not the
// before-connect variant for servers that refuse unauthenticated clients.
//
// The password passes through to the IRC connection and nowhere else: these
// commands are not messages, so nothing is stored or echoed, and the debug
// wire log prints command names only.

const accountRegistrationCap = "draft/account-registration"

// maxRegistrationField bounds what we accept for an account name, email
// address, password or code before putting it on the wire.
const maxRegistrationField = 300

// registrationInfo reads the capability's value: a comma-separated list of
// keys, some with values. "Clients MUST ignore every token with a key that
// they don't understand, and MUST ignore any value in these tokens" (other
// than the ones defined to carry one).
func registrationInfo(c Conn) *RegistrationInfo {
	// Not over plaintext: REGISTER carries the new account's password, and
	// the rule for passwords is the handshake's — never on an unencrypted
	// connection, even where the configuration allows one.
	if !c.CapEnabled(accountRegistrationCap) || !c.Secure() {
		return nil
	}
	info := &RegistrationInfo{}
	for _, tok := range strings.Split(c.CapValue(accountRegistrationCap), ",") {
		key, val, _ := strings.Cut(tok, "=")
		switch key {
		case "custom-account-name":
			info.CustomName = true
		case "email-required":
			info.EmailRequired = true
		case "min-password-length":
			info.MinPassword = positiveInt(val)
		case "max-password-length":
			info.MaxPassword = positiveInt(val)
		}
	}
	return info
}

// positiveInt parses a small positive number, 0 for anything else.
func positiveInt(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 || n > 1<<20 {
		return 0
	}
	return n
}

// registrationToken reports whether s can be one middle parameter of a
// command: non-empty, bounded, no spaces or control characters, and not
// starting with ':' (which would make it a trailing parameter).
func registrationToken(s string) bool {
	if s == "" || len(s) > maxRegistrationField || s[0] == ':' {
		return false
	}
	return !strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r == 0x7f })
}

func orStar(s string) string {
	if s == "" {
		return "*"
	}
	return s
}

// registrationConn resolves the request's network to a connection that has
// the capability, or answers the request with an error.
func (s *Session) registrationConn(seq int64, network string) (Conn, bool) {
	c, ok := s.conn(seq, network)
	if !ok {
		return nil, false
	}
	if !c.CapEnabled(accountRegistrationCap) {
		s.push(errEnvelope(seq, "unavailable", "this network does not offer account registration"))
		return nil, false
	}
	if !c.Secure() {
		s.push(errEnvelope(seq, "unavailable", "account registration needs an encrypted (TLS) connection: the password would be sent in the clear"))
		return nil, false
	}
	return c, true
}

func (s *Session) handleRegisterAccount(_ context.Context, env Envelope) {
	var d RegisterAccountReq
	if err := json.Unmarshal(env.Data, &d); err != nil || d.Network == "" {
		s.push(errEnvelope(env.Seq, "bad_request", "register_account needs a network"))
		return
	}
	account, email := orStar(d.Account), orStar(d.Email)
	if !registrationToken(account) || !registrationToken(email) {
		s.push(errEnvelope(env.Seq, "bad_request", "account name and email address cannot contain spaces"))
		return
	}
	// The password is the last parameter, so it may contain spaces — but it
	// must be something, and a line break would end the command early.
	if d.Password == "" || len(d.Password) > maxRegistrationField || strings.ContainsAny(d.Password, "\r\n\x00") {
		s.push(errEnvelope(env.Seq, "bad_request", "a password is required"))
		return
	}
	c, ok := s.registrationConn(env.Seq, d.Network)
	if !ok {
		return
	}
	s.sendRegistration(env.Seq, c, &ircv4.Message{Command: "REGISTER", Params: []string{account, email, d.Password}})
}

func (s *Session) handleVerifyAccount(_ context.Context, env Envelope) {
	var d VerifyAccountReq
	if err := json.Unmarshal(env.Data, &d); err != nil || d.Network == "" {
		s.push(errEnvelope(env.Seq, "bad_request", "verify_account needs a network"))
		return
	}
	account := orStar(d.Account)
	if !registrationToken(account) || !registrationToken(d.Code) {
		s.push(errEnvelope(env.Seq, "bad_request", "a verification code without spaces is required"))
		return
	}
	c, ok := s.registrationConn(env.Seq, d.Network)
	if !ok {
		return
	}
	s.sendRegistration(env.Seq, c, &ircv4.Message{Command: "VERIFY", Params: []string{account, d.Code}})
}

// pendingRegistration is the request a network's answer is awaited for.
type pendingRegistration struct {
	s       *Session
	step    string // "register" | "verify"
	account string // as requested; "" when it was "*" (our nick)
	id      uint64 // this reservation, among all ever made
	gen     uint64 // the connection generation it was sent on; 0 until sent
}

// claimRegistration reserves a network's one registration slot and returns
// the reservation's id (0: the slot is taken). The server's answers carry
// no hint of who asked, so only one REGISTER/VERIFY may be outstanding per
// network, and its answer goes to that session alone: two requests at once
// — from two browsers, or one dialog reopened — would otherwise both take
// the first success as their own, and the second would save a password the
// account does not have.
//
// The slot has no time limit. It is released by the answer to THIS request
// (relayRegistration) or when the connection it was sent on is replaced
// (clearRegistration): an answer that merely arrives late must not be
// taken for the answer to a request made since.
func (h *Hub) claimRegistration(network string, p pendingRegistration) uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, busy := h.regPending[network]; busy {
		return 0
	}
	h.regSeq++
	p.id = h.regSeq
	h.regPending[network] = p
	return p.id
}

// sentRegistration records the connection generation a reservation's
// command was queued on — unless that connection is no longer the current
// one, in which case the reservation is released and false returned: its
// answer will not come. The comparison and the stamp are ONE step under the
// lock that clearRegistration takes. Done separately, a reconnect handled in
// between would find the reservation unstamped and leave it, and the stale
// generation stamped afterwards would hold the slot on the new connection.
// (current is read inside the lock: the generation has already gone up when
// a new attempt is announced, so either this sees the new number, or the
// announcement's clear runs after the stamp and removes it.)
func (h *Hub) sentRegistration(network string, id, gen uint64, current func() uint64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	p, ok := h.regPending[network]
	if !ok || p.id != id {
		return false // released meanwhile (the network was stopped)
	}
	if current() != gen {
		delete(h.regPending, network)
		return false
	}
	p.gen = gen
	h.regPending[network] = p
	return true
}

// releaseRegistration frees the slot if reservation id still holds it.
func (h *Hub) releaseRegistration(network string, id uint64) {
	h.mu.Lock()
	if p, ok := h.regPending[network]; ok && p.id == id {
		delete(h.regPending, network)
	}
	h.mu.Unlock()
}

// clearRegistration frees a network's slot when a new connection attempt
// (generation gen) is announced — but only a reservation sent on an EARLIER
// generation: the announcement can reach the hub after the new connection
// has registered and a fresh request has gone out on it, and that one must
// keep its slot. A reservation not yet sent (gen 0) is left to its sender.
//
// The removal and its notice happen under regMu, the lock a request holds
// from its claim to its acknowledgment: so the notice for the old request
// is queued for the browser before a new request on this network can be
// acknowledged (the dialog tells them apart only by step), and never
// between another request's stamp and its acknowledgment.
func (h *Hub) clearRegistration(network string, gen uint64) {
	h.regMu.Lock()
	defer h.regMu.Unlock()
	h.mu.Lock()
	p, ok := h.regPending[network]
	lost := ok && p.gen != 0 && p.gen < gen
	if lost {
		delete(h.regPending, network)
	}
	h.mu.Unlock()
	if lost {
		h.lostRegistration(network, p)
	}
}

// dropRegistration removes whatever registration is pending on a network
// whose connection object is going away, and tells its owner — under regMu,
// like clearRegistration.
func (h *Hub) dropRegistration(network string) {
	h.regMu.Lock()
	defer h.regMu.Unlock()
	h.mu.Lock()
	p, pending := h.regPending[network]
	delete(h.regPending, network)
	h.mu.Unlock()
	if pending {
		h.lostRegistration(network, p)
	}
}

// lostRegistration tells the session whose request was pending that its
// answer will not come: the connection it was sent on is gone. Without
// this the dialog would go on holding the exchange — and the password it
// sent — as still owed, and could later take another exchange's outcome
// for it. It arrives as an ordinary failure of that step, so the dialog
// ends the exchange exactly as it would on the server's own refusal.
func (h *Hub) lostRegistration(network string, p pendingRegistration) {
	p.s.push(envelope("account_registration", 0, AccountRegistrationData{
		Network: network, Step: p.step, Result: "failed", Code: "CONNECTION_LOST", Account: p.account,
		Message: "The connection to the network was replaced before the server answered. If the account was created all the same, registering again will say so.",
	}))
}

// sendRegistration sends the command and acks the request. The error text
// never includes the message: it carries the password.
func (s *Session) sendRegistration(seq int64, c Conn, msg *ircv4.Message) {
	// regMu from the claim to the acknowledgment: the server's answer
	// (relayRegistration takes the same lock) must not be handled in
	// between. The writer can send the moment SendSecret has queued the
	// command, and a fast server answers at once — before the reservation
	// is stamped, the answer would consume it and this request would then
	// report a failure for a registration that succeeded; before the "ok",
	// the dialog would see the result ahead of the acknowledgment it
	// records its credentials on.
	s.hub.regMu.Lock()
	defer s.hub.regMu.Unlock()
	p := pendingRegistration{s: s, step: strings.ToLower(msg.Command)}
	if account := msg.Param(0); account != "*" {
		p.account = account
	}
	id := s.hub.claimRegistration(c.Name(), p)
	if id == 0 {
		s.push(errEnvelope(seq, "busy", "a registration on this network is still waiting for the server's answer; it is released when that arrives or the network reconnects"))
		return
	}
	// SendSecret: the encryption check is repeated where the command is
	// actually queued — the connection may have been replaced since
	// registrationConn looked — and it says which connection that was.
	gen, err := c.SendSecret(msg)
	if err != nil {
		s.hub.releaseRegistration(c.Name(), id)
		if errors.Is(err, irc.ErrInsecure) {
			s.push(errEnvelope(seq, "unavailable", "account registration needs an encrypted (TLS) connection: the password would be sent in the clear"))
			return
		}
		s.push(errEnvelope(seq, "send_failed", "could not send the request to the server; try again"))
		return
	}
	if !s.hub.sentRegistration(c.Name(), id, gen, c.ConnGeneration) {
		// Queued on a connection that is already being replaced (or gone):
		// its answer will not come.
		s.push(errEnvelope(seq, "send_failed", "the connection dropped as the request was sent; try again once it is back"))
		return
	}
	s.push(envelope("ok", seq, nil))
}

// relayRegistration pushes the server's answer to a REGISTER or VERIFY:
//
//	REGISTER SUCCESS <account> <message>
//	REGISTER VERIFICATION_REQUIRED <account> <message>
//	VERIFY SUCCESS <account> <message>
//	FAIL REGISTER|VERIFY <code> [<account>] <message>
//
// It reports whether the line was one of these.
func (h *Hub) relayRegistration(ev irc.Event) bool {
	if cmd := ev.Msg.Command; cmd != "REGISTER" && cmd != "VERIFY" && cmd != "FAIL" {
		return false
	}
	// Behind any request still being sent and acknowledged: see
	// sendRegistration.
	h.regMu.Lock()
	defer h.regMu.Unlock()
	m := ev.Msg
	d := AccountRegistrationData{Network: ev.Network}
	command, rest := m.Command, m.Params
	if command == "FAIL" {
		if len(rest) < 2 {
			return false
		}
		command, rest = rest[0], rest[1:]
		d.Result, d.Code = "failed", clampServerInfo(rest[0])
		rest = rest[1:]
	} else if len(rest) > 0 {
		switch rest[0] {
		case "SUCCESS":
			d.Result = "success"
		case "VERIFICATION_REQUIRED":
			d.Result = "verification_required"
		default:
			return false
		}
		rest = rest[1:]
	} else {
		return false
	}
	switch command {
	case "REGISTER":
		d.Step = "register"
	case "VERIFY":
		d.Step = "verify"
	default:
		return false
	}
	// What is left is [<account>] <message>: the message is last.
	if len(rest) > 0 {
		d.Message = clampServerInfo(rest[len(rest)-1])
	}
	if len(rest) > 1 {
		d.Account = clampServerInfo(rest[0])
	}
	// To the session that asked, and only to it — and only if this is the
	// answer to what it asked: the same step, and the same account where
	// both name one. Anything else (a late answer to an earlier request,
	// something nobody asked for) is delivered to no one and leaves the slot
	// as it is.
	h.mu.Lock()
	p, waiting := h.regPending[ev.Network]
	matches := waiting && p.step == d.Step &&
		(p.account == "" || d.Account == "" || d.Account == "*" || strings.EqualFold(p.account, d.Account))
	if matches {
		delete(h.regPending, ev.Network)
	}
	h.mu.Unlock()
	if matches {
		p.s.push(envelope("account_registration", 0, d))
	}
	return true
}
