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
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	ircv4 "gopkg.in/irc.v4"
)

// wantedCaps is the capability set we negotiate: the ratified IRCv3 set
// plus the draft caps CLAUDE.md treats as required (sasl is appended when
// configured). Caps the server doesn't offer are simply not requested.
// sts is deliberately absent — the spec forbids requesting it; it is
// handled out-of-band at CAP LS (see sts.go).
var wantedCaps = []string{
	"account-notify",
	"account-tag",
	"away-notify",
	"batch",
	"cap-notify",
	"chghost",
	// draft/account-registration: REGISTER / VERIFY, driven from the
	// network form's "Register account" dialog (hub/accountreg.go).
	"draft/account-registration",
	"draft/chathistory",
	// draft/metadata-2, read side: display names and avatars (metadata.go).
	"draft/metadata-2",
	"draft/multiline",
	"draft/event-playback",
	"draft/message-redaction",
	"draft/no-implicit-names", // pre-ratification name, see Manager.noImplicitNames
	// draft/channel-rename: the server tells us a channel changed its name
	// (RENAME) instead of faking a PART and JOIN — see roster.renameChannel.
	"draft/channel-rename",
	// draft/extended-isupport: RPL_ISUPPORT before registration completes,
	// see handleCapACK and Manager.register.
	"draft/extended-isupport",
	// draft/oper-tag (https://ircv3.net/specs/extensions/oper-tag, work in
	// progress, fetched 2026-12-17): the server tags what an IRC operator
	// sends with draft/oper[=<name>]. Nothing to do here but ask; the
	// browser reads the tag off the stored line and marks the message.
	"draft/oper-tag",
	// draft/pre-away: AWAY before registration, and "AWAY *" for "not
	// present, no reason given" — see preaway.go.
	"draft/pre-away",
	"draft/read-marker",
	"echo-message",
	"extended-join",
	"extended-monitor",
	"invite-notify",
	"labeled-response",
	"message-tags",
	"multi-prefix",
	"no-implicit-names",
	"server-time",
	// setname is negotiated for completeness of the ratified IRCv3 set
	// (CLAUDE.md protocol scope). Incoming SETNAME is accepted and dropped:
	// the roster tracks no per-user realname to update, and realname is
	// surfaced on demand via WHOIS (311/354), not from live state.
	"setname",
	"standard-replies",
	"userhost-in-names",
}

var wantedCapSet = func() map[string]bool {
	m := make(map[string]bool, len(wantedCaps))
	for _, c := range wantedCaps {
		m[c] = true
	}
	return m
}()

// Connection registration: PASS/NICK/USER, capability negotiation, and
// SASL PLAIN. Implements:
//
//   - RFC 2812 §3.1 registration, with fallback nicks on 433/436/437.
//   - IRCv3 Capability Negotiation, version 302
//     (https://ircv3.net/specs/extensions/capability-negotiation, fetched
//     2026-07-14): CAP LS 302, multiline replies (an "*" parameter before
//     the capability list on all but the last line), capability values
//     (name=value), REQ/ACK/NAK, and registration being suspended until
//     CAP END.
//   - IRCv3.1 SASL (https://ircv3.net/specs/extensions/sasl-3.1, fetched
//     2026-07-14) with the mechanisms in sasl.go. CAP END is deferred until
//     the SASL exchange completes, as the spec recommends. Re-authentication
//     after registration (SASL 3.2) lives in reauth.go.
//
// The state machine is pure: callers feed each server message to handle()
// and write the returned messages to the connection. That keeps every
// parsing path table-testable without a socket.

type hsPhase int

const (
	hsCapLS         hsPhase = iota // waiting for the (possibly multiline) CAP LS reply
	hsCapAck                       // sent CAP REQ :sasl, waiting for ACK/NAK
	hsAuthChallenge                // AUTHENTICATE exchange: "+" challenge, then 903/904 (no separate result phase)
	hsAwaitWelcome                 // sent CAP END, waiting for 001
	hsDone
)

type handshake struct {
	cfg        *Config
	phase      hsPhase
	caps       map[string]string // accumulated across multiline CAP LS
	enabled    map[string]bool   // caps the server ACKed
	nick       string            // current nick, updated by 433/436/437 fallback and 001
	nickTries  int
	saslDone   bool
	nakRetried bool // one sasl-only retry after a NAK of the full set
	lastReq    []string
	mech       saslMech // chosen SASL mechanism, built at CAP LS
	mechErr    error    // mechanism unavailable; abort after CAP ACK

	// secure is whether this connection runs over TLS; it gates STS
	// handling (see sts.go). stsDuration is set when a secure CAP LS
	// carries a duration policy, for the manager to persist.
	secure bool
	// sentAway is set when capEnd put an "AWAY *" on the wire ahead of CAP
	// END (draft/pre-away); the manager takes note and clears it.
	sentAway    bool
	stsDuration *time.Duration
	passSent    bool // PASS emitted (avoid double-send across start/CAP LS)
	// challengeBuf accumulates a server SASL challenge split across
	// 400-byte AUTHENTICATE lines (reassembled before decoding).
	challengeBuf string
}

func newHandshake(cfg *Config) *handshake {
	return &handshake{
		cfg:     cfg,
		phase:   hsCapLS,
		caps:    make(map[string]string),
		enabled: make(map[string]bool),
		nick:    cfg.Nick,
		// register overwrites this with the effective transport (including an
		// STS upgrade). The configured value is the safe default for pure state-
		// machine callers and tests.
		secure: cfg.TLS,
	}
}

func newMsg(cmd string, params ...string) *ircv4.Message {
	return &ircv4.Message{Command: cmd, Params: params}
}

// start returns the messages that open registration. Sending CAP LS
// suspends registration server-side until CAP END ("the server MUST not
// complete registration until the client sends a CAP END command"), which
// gives SASL room to run; servers without CAP support ignore it and
// register us directly.
func (h *handshake) start() []*ircv4.Message {
	// On a SECURE link send the full opening burst. On an INSECURE link that
	// carries credentials, send ONLY CAP LS: this connection exists solely to
	// discover an STS upgrade, and NICK/USER can contain stable identity data
	// (username/realname) that should not leak on the cleartext discovery leg.
	// If no STS port is advertised, handleCapLS fails closed; if it is, the fresh
	// secure handshake below sends PASS/NICK/USER normally. Thus delaying the
	// identity has no additional non-CAP compatibility cost on this path — an
	// insecure credentialed connection is never allowed to register anyway.
	out := []*ircv4.Message{newMsg("CAP", "LS", "302")}
	if !h.secure && (h.cfg.Pass != "" || h.cfg.SASL != nil) {
		return out
	}
	if h.secure {
		out = append(out, h.passLine()...)
	}
	username := h.cfg.Username
	if username == "" {
		username = h.cfg.Nick
	}
	realname := h.cfg.Realname
	if realname == "" {
		realname = h.cfg.Nick
	}
	return append(out,
		newMsg("NICK", h.nick),
		newMsg("USER", username, "0", "*", realname),
	)
}

// passLine returns the PASS message the first time it is called (empty
// when no server password is configured or PASS was already sent). It is
// called only for a connection whose actual transport is secure.
func (h *handshake) passLine() []*ircv4.Message {
	if h.cfg.Pass == "" || h.passSent {
		return nil
	}
	h.passSent = true
	return []*ircv4.Message{newMsg("PASS", h.cfg.Pass)}
}

// handle processes one server message during registration. It returns the
// messages to send in response and done=true once the server has accepted
// registration (001). A non-nil error aborts the connection attempt.
func (h *handshake) handle(m *ircv4.Message) (out []*ircv4.Message, done bool, err error) {
	switch m.Command {
	case "PING":
		// Bound the echoed token: 005 (which can raise/lower LINELEN)
		// arrives only after 001, so registration always runs at the
		// default limit — but a hostile server can still PING an over-long
		// token here and loop the connection before it registers.
		return []*ircv4.Message{boundedPong(m, defaultLineLen)}, false, nil

	case "ERROR":
		return nil, false, fmt.Errorf("server error: %s", m.Trailing())

	case "CAP":
		return h.handleCAP(m)

	case "AUTHENTICATE":
		return h.handleAuthenticate(m)

	case "001": // RPL_WELCOME: registration accepted
		return h.handleWelcome(m)

	case "433", "436", "437": // ERR_NICKNAMEINUSE, ERR_NICKCOLLISION, ERR_UNAVAILRESOURCE
		// 437 (RFC 2812 §5.2) is the nick-delay reply: the nick is held
		// after a split or a recent change (Solanum/Charybdis family), not
		// owned by anyone, but it is just as unusable right now. Fall back
		// like 433 — passing it through left registration hanging until
		// HandshakeTimeout, and the reconnect retried the same held nick.
		return h.handleNickInUse()

	case "432": // ERR_ERRONEUSNICKNAME
		return nil, false, fmt.Errorf("server rejected nickname %q", h.nick)

	case "464": // ERR_PASSWDMISMATCH
		return nil, false, errors.New("server password rejected (464)")

	case "900": // RPL_LOGGEDIN — informational; 903 confirms completion
		return nil, false, nil

	case "902": // ERR_NICKLOCKED
		return nil, false, errors.New("SASL: nick locked by services (902)")

	case "903": // RPL_SASLSUCCESS
		// A 903 is only meaningful once a mechanism is actually in flight.
		// Before CAP negotiation builds one, h.mech is nil: an unsolicited
		// or forged early 903 would otherwise set saslDone and let the
		// following 001 through the fail-closed guard, accepting an
		// unauthenticated session (notably skipping SCRAM's server-
		// signature check). Refuse it when SASL was configured; ignore the
		// stray reply otherwise.
		if h.mech == nil {
			if h.cfg.SASL != nil {
				return nil, false, errors.New("SASL: server reported success (903) before authentication began")
			}
			return nil, false, nil
		}
		// Do not trust a success the mechanism has not actually
		// completed: for SCRAM this forces the server-signature
		// verification (RFC 5802 §5), so an impostor server or MITM
		// cannot skip the server-final and claim success.
		if !h.mech.completed() {
			return nil, false, fmt.Errorf("SASL %s: server reported success before the exchange completed (missing server verification)", h.mech.Name())
		}
		h.saslDone = true
		h.phase = hsAwaitWelcome
		return h.capEnd(nil), false, nil

	case "904": // ERR_SASLFAIL
		return nil, false, errors.New("SASL authentication failed (904): bad credentials?")

	case "905": // ERR_SASLTOOLONG
		return nil, false, errors.New("SASL: AUTHENTICATE line too long (905)")

	case "906": // ERR_SASLABORTED
		return nil, false, errors.New("SASL: authentication aborted (906)")

	case "907": // ERR_SASLALREADY
		return nil, false, errors.New("SASL: unexpected re-authentication rejection (907)")

	case "908": // RPL_SASLMECHS — informational; a 904 follows
		return nil, false, nil
	}

	// Anything else (020, 042, snotices, ...) is passed through by the
	// caller as a regular event.
	return nil, false, nil
}

// handleWelcome processes RPL_WELCOME (001): registration is accepted unless
// SASL was configured but never completed — fail closed rather than fall
// through to an unauthenticated session (the server SHOULD have sent 906).
func (h *handshake) handleWelcome(m *ircv4.Message) (out []*ircv4.Message, done bool, err error) {
	// A non-CAP server can send 001 without ever giving handleCapLS the chance
	// to run the post-STS credential gate. Refuse that alternate completion path
	// too: withheld PASS must not become an apparently successful anonymous
	// registration, and configured SASL must never be bypassed.
	if !h.secure && h.cfg.Pass != "" {
		return nil, false, errors.New("registered over plaintext without sending PASS; password authentication requires TLS")
	}
	if !h.secure && h.cfg.SASL != nil {
		return nil, false, errors.New("registered over plaintext before SASL authentication; password authentication requires TLS")
	}
	if h.cfg.SASL != nil && !h.saslDone {
		return nil, false, errors.New("registered before SASL authentication completed")
	}
	h.phase = hsDone
	// 001's first param is the nick the server knows us by — authoritative if
	// it truncated or otherwise changed ours. Clone: it aliases the parsed
	// welcome line and is retained in m.nick for the connection's life.
	// An over-cap nick fails registration (fail closed, normal backoff): the
	// retained nick is folded on nearly every later line, so accepting a huge
	// one sets up an allocation amplifier — and truncating it would break
	// own-message classification (see maxAuthoritativeNickBytes).
	if p := m.Param(0); p != "" && p != "*" {
		if len(p) > maxAuthoritativeNickBytes {
			return nil, false, fmt.Errorf("server assigned a %d-byte nick (cap %d)", len(p), maxAuthoritativeNickBytes)
		}
		h.nick = strings.Clone(p)
	}
	return nil, true, nil
}

// handleNickInUse processes ERR_NICKNAMEINUSE/ERR_NICKCOLLISION/
// ERR_UNAVAILRESOURCE (433/436/437) with fallbacks that are NEVER longer than
// the rejected nick. These mean the nick is in use or held — an INVALID (e.g.
// over-NICKLEN) nick is a 432 — so the rejected nick is a valid length for
// this server. We therefore REPLACE its
// last rune with the attempt's digit rather than appending, which could push a
// max-length nick past a small NICKLEN and loop forever (NICKLEN isn't known
// until 005, after registration). Gives up after three tries.
func (h *handshake) handleNickInUse() (out []*ircv4.Message, done bool, err error) {
	// No NICK was sent on an insecure credentialed STS-discovery leg. A forged
	// 433/436/437 must not trick us into revealing a derived fallback before the
	// secure redial.
	if !h.secure && (h.cfg.Pass != "" || h.cfg.SASL != nil) {
		return nil, false, errors.New("server requested a nickname retry before the secure STS redial")
	}
	h.nickTries++
	if h.nickTries > 3 {
		return nil, false, fmt.Errorf("nickname %q and all fallbacks are in use", h.cfg.Nick)
	}
	h.nick = fallbackNick(h.cfg.Nick, h.nickTries)
	return []*ircv4.Message{newMsg("NICK", h.nick)}, false, nil
}

// fallbackNick derives a 433 fallback of the same length or shorter than nick:
// the last rune becomes the attempt's digit (1..3). A single-rune nick can't
// take a trailing digit (a nick must start with a letter), so it substitutes
// an alternate letter.
func fallbackNick(nick string, attempt int) string {
	runes := []rune(nick)
	if len(runes) <= 1 {
		base := 'a'
		if len(runes) == 1 {
			base = runes[0]
		}
		// Next distinct letters, wrapping a..z (a nick must start with a letter).
		n := (int(base-'a') + attempt) % 26
		if n < 0 {
			n += 26
		}
		return string(rune('a' + n))
	}
	// Replace the last rune with a digit distinct from what's already there, so
	// a nick that ALREADY ends in a digit (e.g. "at1") doesn't map back to
	// itself and waste one of the three retries.
	digits := []rune("123456789")
	pick := make([]rune, 0, len(digits))
	for _, d := range digits {
		if d != runes[len(runes)-1] {
			pick = append(pick, d)
		}
	}
	runes[len(runes)-1] = pick[(attempt-1)%len(pick)]
	return string(runes)
}

func (h *handshake) handleCAP(m *ircv4.Message) ([]*ircv4.Message, bool, error) {
	if len(m.Params) < 2 {
		return nil, false, fmt.Errorf("malformed CAP reply: %q", m.String())
	}
	switch strings.ToUpper(m.Params[1]) {
	case "LS":
		return h.handleCapLS(m)
	case "ACK":
		return h.handleCapACK(m)
	case "NAK":
		return h.handleCapNAK()
	}
	// NEW/DEL/LIST during registration: nothing to do yet.
	return nil, false, nil
}

func (h *handshake) handleCapLS(m *ircv4.Message) ([]*ircv4.Message, bool, error) {
	if h.phase != hsCapLS {
		return nil, false, nil
	}
	// Multiline form: CAP <nick> LS * :<caps> — a lone "*" before the
	// capability list means more lines follow.
	more := len(m.Params) >= 4 && m.Params[2] == "*"
	parseCapList(m.Params[len(m.Params)-1], h.caps)
	if more {
		return nil, false, nil
	}
	// STS (sts.go): on an insecure connection a valid port upgrades the
	// connection (abort, secure redial); on a secure one the duration
	// policy is recorded for the manager to persist. Never requested
	// with CAP REQ.
	if val, ok := h.caps["sts"]; ok {
		v := parseSTS(val)
		if !h.secure && v.port > 0 {
			return nil, false, errSTSUpgrade{port: v.port}
		}
		if h.secure && v.hasDuration {
			d := v.duration
			h.stsDuration = &d
		}
	}
	// CAP LS is attacker-controlled on a plaintext connection. In particular,
	// an active attacker can strip both the STS port and SCRAM from the SASL
	// mechanism list, making automatic SASL fall back to PLAIN. Once the STS
	// upgrade decision above is final, fail closed before PASS, CAP REQ, or
	// AUTHENTICATE can disclose or expose password-derived credentials. IRCv3
	// STS requires the upgrade to happen at capability-negotiation time; the
	// gate deliberately uses h.secure (the real connection), not cfg.TLS.
	if !h.secure && (h.cfg.Pass != "" || h.cfg.SASL != nil) {
		return nil, false, errors.New("IRC password authentication requires TLS")
	}
	if err := h.chooseMech(); err != nil {
		return nil, false, err
	}
	// The STS and credential-safety decisions are complete: PASS can only be
	// emitted on the secure path.
	out := h.passLine()
	reqs := h.capsToRequest()
	if len(reqs) == 0 {
		h.phase = hsAwaitWelcome
		return h.capEnd(out), false, nil
	}
	h.phase = hsCapAck
	h.lastReq = reqs
	return append(out, newMsg("CAP", "REQ", strings.Join(reqs, " "))), false, nil
}

// chooseMech picks and builds the SASL mechanism from the advertised
// list (empty when the server didn't advertise one under CAP 302). When
// our mechanism isn't offered we still REQ sasl and only quit after the
// ACK — the conventional client flow (and the one irctest asserts);
// either way we never fall through to an unauthenticated session.
func (h *handshake) chooseMech() error {
	if h.cfg.SASL == nil {
		return nil
	}
	mechs, offered := h.caps["sasl"]
	if !offered {
		return errors.New("SASL configured but the server does not offer the sasl capability")
	}
	mech, err := newMech(h.cfg.SASL, mechs)
	if err != nil {
		h.mechErr = err
	}
	h.mech = mech
	return nil
}

func (h *handshake) handleCapACK(m *ircv4.Message) ([]*ircv4.Message, bool, error) {
	if h.phase != hsCapAck {
		return nil, false, nil
	}
	for _, tok := range strings.Fields(m.Params[len(m.Params)-1]) {
		if name, ok := strings.CutPrefix(tok, "-"); ok {
			delete(h.enabled, name)
		} else if wantedCapSet[tok] || tok == "sasl" {
			// Accept only a cap we actually requested (wanted set, plus sasl
			// which is negotiated separately), and clone it off the parsed ACK
			// line: a hostile server could otherwise ACK an unbounded stream of
			// junk names, each pinning its ~16 KiB line and seeding m.caps.
			h.enabled[strings.Clone(tok)] = true
		}
	}
	if h.cfg.SASL != nil && h.enabled["sasl"] && h.mechErr != nil {
		return []*ircv4.Message{newMsg("QUIT", "SASL mechanism unavailable")}, false, h.mechErr
	}
	// draft/extended-isupport (https://ircv3.net/specs/extensions/
	// extended-isupport, work in progress, fetched 2026-12-17): with the
	// capability enabled "the server MUST accept ISUPPORT commands before
	// connection registration completes", and it "MAY skip the RPL_ISUPPORT
	// replies usually sent when connection registration completes, if it
	// already sent all information". So ask now: the answer (005 lines in a
	// draft/isupport batch) is applied as it arrives (Manager.register), and
	// NICKLEN, CASEMAPPING, LINELEN and friends are known before 001.
	var out []*ircv4.Message
	if h.enabled["draft/extended-isupport"] {
		out = append(out, newMsg("ISUPPORT"))
	}
	if h.mech != nil && h.enabled["sasl"] && !h.saslDone {
		h.phase = hsAuthChallenge
		return append(out, newMsg("AUTHENTICATE", h.mech.Name())), false, nil
	}
	h.phase = hsAwaitWelcome
	return h.capEnd(out), false, nil
}

func (h *handshake) handleCapNAK() ([]*ircv4.Message, bool, error) {
	if h.phase != hsCapAck {
		return nil, false, nil
	}
	// REQ is all-or-nothing (spec: "accepted as a whole, or rejected
	// entirely"). A NAK of offered caps is abnormal; retry once with
	// just sasl — that one we cannot proceed without.
	if h.cfg.SASL != nil {
		if !h.nakRetried && len(h.lastReq) > 1 {
			h.nakRetried = true
			h.lastReq = []string{"sasl"}
			return []*ircv4.Message{newMsg("CAP", "REQ", "sasl")}, false, nil
		}
		return nil, false, errors.New("server refused the capability request including sasl")
	}
	h.phase = hsAwaitWelcome
	return h.capEnd(nil), false, nil
}

func (h *handshake) handleAuthenticate(m *ircv4.Message) ([]*ircv4.Message, bool, error) {
	if h.phase != hsAuthChallenge || h.mech == nil {
		return nil, false, nil
	}
	out, err := saslStep(h.mech, &h.challengeBuf, m.Param(0))
	return out, false, err
}

// saslStep feeds one server AUTHENTICATE argument to mech and returns the
// client's reply lines (none while a multi-line challenge is still
// arriving). buf is the caller's reassembly buffer. Shared by registration
// (handshake) and post-registration re-authentication (reauth.go). A
// non-nil error means the exchange cannot continue; when the mechanism
// itself rejected the challenge the returned lines hold the "AUTHENTICATE *"
// abort to send first.
func saslStep(mech saslMech, buf *string, arg string) ([]*ircv4.Message, error) {
	// A server AUTHENTICATE carries the base64 challenge, or "+" for an
	// empty one. Per SASL 3.2 a challenge longer than 400 bytes is split
	// across consecutive lines: a 400-byte chunk means more follows; a
	// shorter chunk (or a trailing "+" when the total was a multiple of
	// 400) terminates. Reassemble before decoding.
	if arg != "+" {
		// Bound the reassembly: a hostile server can stream 400-byte
		// chunks forever ("more follows") and exhaust memory. Real SASL
		// challenges — including SCRAM's server-first message — are well
		// under 1 KB; cap well above that and tear the connection down on
		// overflow rather than accumulate unbounded.
		if len(*buf)+len(arg) > maxSASLChallenge {
			*buf = ""
			return nil, fmt.Errorf("SASL: server challenge exceeds %d bytes", maxSASLChallenge)
		}
		*buf += arg
	}
	if len(arg) == 400 {
		return nil, nil // more chunks coming
	}
	full := *buf
	*buf = ""
	if full == "" {
		full = "+" // empty challenge
	}
	challenge, err := decodeChallenge(full)
	if err != nil {
		return nil, err
	}
	resp, err := mech.respond(challenge)
	if err != nil {
		// Abort the exchange; the connection attempt then fails and retries.
		return []*ircv4.Message{newMsg("AUTHENTICATE", "*")}, fmt.Errorf("SASL %s: %w", mech.Name(), err)
	}
	var out []*ircv4.Message
	for _, chunk := range chunkAuthenticate(base64.StdEncoding.EncodeToString(resp)) {
		out = append(out, newMsg("AUTHENTICATE", chunk))
	}
	return out, nil
}

// decodeChallenge base64-decodes a server AUTHENTICATE argument; "+"
// means an empty challenge.
func decodeChallenge(arg string) ([]byte, error) {
	if arg == "+" || arg == "" {
		return nil, nil
	}
	b, err := base64.StdEncoding.DecodeString(arg)
	if err != nil {
		return nil, fmt.Errorf("SASL: undecodable server challenge: %w", err)
	}
	return b, nil
}

// capsToRequest is the sorted intersection of what we want and what the
// server offers.
func (h *handshake) capsToRequest() []string {
	var out []string
	for name := range h.caps {
		if wantedCapSet[name] {
			out = append(out, name)
		}
	}
	if h.cfg.SASL != nil {
		if _, ok := h.caps["sasl"]; ok {
			out = append(out, "sasl")
		}
	}
	sort.Strings(out)
	return out
}

// parseCapList adds the entries of one CAP LS capability list
// ("multi-prefix sasl=PLAIN,EXTERNAL server-time") to dst. Values (after
// "=") are a CAP 302 feature and default to "".
// maxAdvertisedCaps bounds the CAP LS accumulation against a server that
// streams unbounded '*'-continued capability lines. Real servers
// advertise a few dozen.
const maxAdvertisedCaps = 512

// maxSASLChallenge caps the reassembled multi-line SASL challenge. Real
// challenges (SCRAM server-first included) are under 1 KB; the generous
// ceiling still bounds a server that streams 400-byte chunks forever.
const maxSASLChallenge = 8192

func parseCapList(list string, dst map[string]string) {
	for _, tok := range strings.Fields(list) {
		name, val, _ := strings.Cut(tok, "=")
		if _, known := dst[name]; !known && len(dst) >= maxAdvertisedCaps {
			continue // bound the map; ignore further new caps
		}
		// Clone: name/val are substrings of the CAP LS line and would pin the
		// whole (up to ~16 KiB) registration line in this map otherwise.
		dst[strings.Clone(name)] = strings.Clone(val)
	}
}

// mechListed reports whether mech occurs in a comma-separated mechanism
// list such as the sasl capability value "PLAIN,EXTERNAL".
func mechListed(list, mech string) bool {
	for _, m := range strings.Split(list, ",") {
		if strings.EqualFold(m, mech) {
			return true
		}
	}
	return false
}
