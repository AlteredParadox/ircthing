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
	"fmt"
	"log"
	"strings"
	"time"

	ircv4 "gopkg.in/irc.v4"
)

// SASL re-authentication after registration (IRCv3 SASL 3.2, "Integration
// with cap-notify" and "SASL Reauthentication",
// https://ircv3.net/specs/extensions/sasl-3.2, fetched 2026-12-17).
//
// When the authentication layer goes away (a services split) the server
// withdraws the capability with CAP DEL :sasl; when it returns it announces
// CAP NEW :sasl[=mechanisms]. Until then we are logged out. The spec's
// sequence for getting the login back is
//
//	Server: CAP modernclient NEW :sasl=PLAIN
//	Client: CAP REQ :sasl
//	Server: CAP modernclient ACK :sasl
//	Client: AUTHENTICATE PLAIN
//	Server: AUTHENTICATE +
//	Client: AUTHENTICATE ...
//
// which is the registration exchange minus CAP END. handleCapNotify issues
// the REQ and, on the ACK, calls beginReauth; the server's AUTHENTICATE
// lines and result numerics then come through handleReauthLine.
//
// The exchange only ever starts on the ACK of a CAP REQ :sasl we sent on
// this connection (saslRequested): the server cannot start one by ACKing a
// capability nobody asked for. An announcement that arrives inside
// reauthMinInterval is not lost — it may be the only one — but deferred and
// answered when the interval has passed.
//
// One attempt per announcement, never a retry loop: the spec's own example
// shows a server disconnecting a client for repeated failed re-auths. A
// failed attempt leaves the session logged out (as it already was) and is
// reported in the log and — via the 90x numerics the hub forwards — in the
// server buffer.
//
// All of this is read-loop state: no locking.

// reauthMinInterval spaces re-authentication attempts on one connection. A
// server flapping CAP DEL/NEW :sasl would otherwise drive a SCRAM PBKDF2
// derivation (iteration count chosen by the server) per flap.
const reauthMinInterval = 10 * time.Second

// saslReauth is one in-flight post-registration SASL exchange.
type saslReauth struct {
	mech saslMech
	buf  string // challenge reassembly (see saslStep)
}

// wantsCap reports whether a capability announced after registration is one
// we negotiate: the static wanted set, plus sasl when SASL is configured
// (it is requested separately at registration, so it is not in wantedCaps).
func (m *Manager) wantsCap(name string) bool {
	return wantedCapSet[name] || (name == "sasl" && m.cfg.SASL != nil)
}

// reauthAllowed gates a re-authentication: only on a TLS connection
// (credentials never go out in cleartext — registration enforces the same),
// and not more often than reauthMinInterval. It is checked twice: before
// requesting a newly announced sasl capability, and again in beginReauth —
// the exchange starts on the server's ACK, and a server can send "CAP ACK
// :sasl" without our having asked.
func (m *Manager) reauthAllowed() bool {
	if m.cfg.SASL == nil || !m.liveSecure {
		return false
	}
	return m.lastReauth.IsZero() || time.Since(m.lastReauth) >= reauthMinInterval
}

// deferReauth remembers a CAP NEW :sasl that arrived inside the re-auth
// interval, with the mechanism list it advertised. Only the interval may
// defer: without SASL configured or on a cleartext connection there is
// nothing to come back to.
func (m *Manager) deferReauth(mechs string) {
	if m.cfg.SASL == nil || !m.liveSecure {
		return
	}
	m.reauthDeferred = true
	if mechs != "" {
		m.pendingCapVals["sasl"] = strings.Clone(mechs)
	} else {
		delete(m.pendingCapVals, "sasl")
	}
}

// retryDeferredReauth answers a deferred CAP NEW :sasl with the CAP REQ it
// was owed, once the interval allows. It returns nothing while the interval
// still runs, and drops the deferral if sasl got enabled or requested some
// other way in the meantime.
func (m *Manager) retryDeferredReauth() []*ircv4.Message {
	if !m.reauthDeferred {
		return nil
	}
	if m.CapEnabled("sasl") || m.saslRequested {
		m.reauthDeferred = false
		return nil
	}
	if !m.reauthAllowed() {
		return nil
	}
	m.reauthDeferred = false
	m.saslRequested = true
	return []*ircv4.Message{newMsg("CAP", "REQ", "sasl")}
}

// forgetReauth drops every trace of a re-authentication: sasl was
// withdrawn, so nothing is in flight, requested or deferred any more.
func (m *Manager) forgetReauth() {
	m.reauth = nil
	m.saslRequested = false
	m.reauthDeferred = false
}

// beginReauth starts the exchange once the server has ACKed sasl: it picks
// the mechanism from the list the announcing CAP NEW advertised and returns
// the opening AUTHENTICATE. An unusable mechanism (e.g. the configured one
// is no longer offered) is logged and nothing is sent.
func (m *Manager) beginReauth() []*ircv4.Message {
	if !m.reauthAllowed() {
		return nil
	}
	mech, err := newMech(m.cfg.SASL, m.CapValue("sasl"))
	if err != nil {
		log.Printf("irc[%s]: SASL re-authentication not attempted: %v", m.cfg.Name, err)
		return nil
	}
	m.reauth = &saslReauth{mech: mech}
	m.lastReauth = time.Now()
	return []*ircv4.Message{newMsg("AUTHENTICATE", mech.Name())}
}

// handleReauthLine advances an in-flight re-authentication with a server
// AUTHENTICATE challenge or a SASL result numeric. It returns lines to send
// and a non-nil error only when the connection must be torn down: a server
// that fails the mechanism's own verification (SCRAM's server signature, RFC
// 5802 §5) or claims success without it is not the server we registered
// with, exactly as during registration. A plain failure (904 etc.) is not
// fatal — we stay connected and logged out.
func (m *Manager) handleReauthLine(in *ircv4.Message) ([]*ircv4.Message, error) {
	ra := m.reauth
	if ra == nil {
		return nil, nil
	}
	switch in.Command {
	case "AUTHENTICATE":
		out, err := saslStep(ra.mech, &ra.buf, in.Param(0))
		if err != nil {
			m.reauth = nil
			return out, fmt.Errorf("re-authentication: %w", err)
		}
		return out, nil
	case "903": // RPL_SASLSUCCESS
		m.reauth = nil
		if !ra.mech.completed() {
			return nil, fmt.Errorf("re-authentication: SASL %s: server reported success before the exchange completed (missing server verification)", ra.mech.Name())
		}
		log.Printf("irc[%s]: SASL re-authentication succeeded (%s)", m.cfg.Name, ra.mech.Name())
	case "902", "904", "905", "906": // NICKLOCKED, SASLFAIL, SASLTOOLONG, SASLABORTED
		m.reauth = nil
		log.Printf("irc[%s]: SASL re-authentication failed (%s); staying connected, logged out", m.cfg.Name, in.Command)
	case "907": // ERR_SASLALREADY: the server kept (or restored) our login itself
		m.reauth = nil
	}
	// 900 (logged in) and 908 (mechanism list; a 904 follows) need no action.
	return nil, nil
}
