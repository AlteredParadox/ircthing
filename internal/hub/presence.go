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
	"time"
)

// Presence: whether anybody is looking at this client, for draft/pre-away
// (see internal/irc/preaway.go). The IRC connections stay up whether or not
// a browser is attached; while none is, they are marked "AWAY *" on
// networks that support it, so the people we share channels with are not
// told we are here when we are not.

// autoAwayKey is the setting that switches this off ("0"). On by default.
const autoAwayKey = "auto_away"

// awayGrace is how long after the last browser session ends we still count
// as attended: a page reload, a phone switching networks or a laptop lid
// must not flap our away status for everyone to see. A variable for tests.
var awayGrace = 60 * time.Second

// autoAwayEnabled reads the setting once. A store error counts as "off":
// a switch the user turned off must not come back on because a read failed.
func (h *Hub) autoAwayEnabled() bool {
	h.awayOnce.Do(func() {
		v, present, err := h.store.SettingValue(context.Background(), autoAwayKey)
		h.awayOn.Store(err == nil && (!present || v != "0"))
	})
	return h.awayOn.Load()
}

// AutoAway reports the setting, for the settings panel.
func (h *Hub) AutoAway() bool { return h.autoAwayEnabled() }

// SetAutoAway stores the setting and applies it to every connection.
func (h *Hub) SetAutoAway(ctx context.Context, on bool) error {
	val := "0"
	if on {
		val = "1"
	}
	if err := h.store.SetSetting(ctx, autoAwayKey, val); err != nil {
		return err
	}
	h.awayOnce.Do(func() { /* nothing to load: the value below is the loaded one */ })
	h.awayOn.Store(on)
	h.syncPresence()
	return nil
}

// unattended is what the connections ask (irc.Config.Unattended): nobody is
// attached — and has not been for awayGrace — and the setting is on. True
// from process start until the first browser attaches.
func (h *Hub) unattended() bool {
	return h.absent.Load() && h.autoAwayEnabled()
}

// sessionAttachedLocked and sessionDetachedLocked keep the grace timer; the
// caller holds h.mu and passes the session count after the change. The
// attach reports whether we just became attended (the caller then syncs,
// outside the lock).
//
// awayGen numbers the grace periods: every attach and every detach starts a
// new one. Timer.Stop cannot recall a callback that has already begun, so a
// stale one may still arrive at the lock later — after a browser came and
// went again — and, seeing no sessions, would end the NEW grace period
// almost as soon as it began. Each callback carries the number it was armed
// with and does nothing if that is no longer current.
func (h *Hub) sessionAttachedLocked() (becameAttended bool) {
	h.awayGen++
	if h.awayTimer != nil {
		h.awayTimer.Stop()
		h.awayTimer = nil
	}
	return h.absent.Swap(false)
}

func (h *Hub) sessionDetachedLocked() {
	if len(h.sessions) > 0 {
		return
	}
	if h.awayTimer != nil {
		h.awayTimer.Stop()
	}
	h.awayGen++
	gen := h.awayGen
	h.awayTimer = time.AfterFunc(awayGrace, func() { h.awayGraceOver(gen) })
}

// awayGraceOver runs when the grace period numbered gen has passed.
func (h *Hub) awayGraceOver(gen uint64) {
	// Decided and recorded under the lock that sessions attach under: a
	// session arriving right now either sees absent already set (and clears
	// it, and syncs), or was counted here.
	h.mu.Lock()
	became := gen == h.awayGen && len(h.sessions) == 0 && !h.absent.Swap(true)
	h.mu.Unlock()
	if became {
		h.syncPresence()
	}
}

// syncPresence has every connection bring its away status in line.
func (h *Hub) syncPresence() {
	h.mu.Lock()
	conns := make([]Conn, 0, len(h.networks))
	for _, c := range h.networks {
		conns = append(conns, c)
	}
	h.mu.Unlock()
	for _, c := range conns {
		c.SyncPresence()
	}
}
