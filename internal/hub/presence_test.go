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
	"testing"
	"time"

	"ircthing/internal/irc"
)

// Attendance, as the connections see it (draft/pre-away): unattended from
// process start until a browser attaches; still attended for a grace period
// after the last one leaves, so a reload does not flap our away status; and
// each real change is passed on to every connection exactly once.
func TestPresenceFollowsSessions(t *testing.T) {
	saved := awayGrace
	awayGrace = 40 * time.Millisecond
	defer func() { awayGrace = saved }()

	h := newTestHub(t)
	conn := &fakeConn{ch: make(chan irc.Event, 1), name: "libera", nick: "AlteredParadox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	syncs := func() int {
		conn.mu.Lock()
		defer conn.mu.Unlock()
		return conn.presenceSyncs
	}
	waitSyncs := func(n int, what string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for syncs() < n && time.Now().Before(deadline) {
			time.Sleep(2 * time.Millisecond)
		}
		if got := syncs(); got != n {
			t.Fatalf("%s: %d presence syncs, want %d", what, got, n)
		}
	}

	if !h.unattended() {
		t.Fatal("a hub nobody has attached to yet reports attended")
	}
	a := h.NewSession()
	if h.unattended() {
		t.Fatal("unattended with a session attached")
	}
	waitSyncs(1, "first browser attaches")
	b := h.NewSession() // a second tab changes nothing
	b.Close()
	waitSyncs(1, "second tab comes and goes")

	// The last one leaves and comes straight back (a reload): no change.
	a.Close()
	if h.unattended() {
		t.Fatal("unattended the moment the last session closed: the grace was skipped")
	}
	a = h.NewSession()
	time.Sleep(3 * awayGrace)
	if h.unattended() {
		t.Fatal("the grace timer fired although a session had returned")
	}
	waitSyncs(1, "reload within the grace")

	// It leaves for good.
	a.Close()
	waitSyncs(2, "grace over")
	if !h.unattended() {
		t.Fatal("still attended after the grace")
	}

	// The switch: off means never unattended, whatever the sessions say;
	// it is persisted, and changing it is passed on.
	if err := h.SetAutoAway(ctx, false); err != nil {
		t.Fatal(err)
	}
	waitSyncs(3, "setting switched off")
	if h.unattended() || h.AutoAway() {
		t.Fatal("unattended with the setting off")
	}
	if v, _ := h.store.Setting(ctx, autoAwayKey); v != "0" {
		t.Fatalf("stored setting = %q, want 0", v)
	}
	if again := New(h.store); again.AutoAway() {
		t.Fatal("a hub started on the same store did not read the setting as off")
	}
	if err := h.SetAutoAway(ctx, true); err != nil {
		t.Fatal(err)
	}
	waitSyncs(4, "setting switched back on")
	if !h.unattended() {
		t.Fatal("attended with the setting on and nobody there")
	}
}

// A grace timer that was stopped too late — its callback had already begun
// — must not end a LATER grace period: the browser came back and left
// again, and the full grace applies from that second departure.
func TestStaleGraceTimerDoesNotCutANewGraceShort(t *testing.T) {
	saved := awayGrace
	awayGrace = time.Hour // only the callbacks invoked by hand below run
	defer func() { awayGrace = saved }()
	h := newTestHub(t)

	a := h.NewSession()
	a.Close() // grace period 1 is armed
	h.mu.Lock()
	stale := h.awayGen
	h.mu.Unlock()

	b := h.NewSession()    // the browser is back: period 1 is void
	b.Close()              // gone again: period 2 begins
	h.awayGraceOver(stale) // period 1's callback arrives late
	if h.unattended() {
		t.Fatal("a stale grace timer ended the new grace period")
	}
	// The current period's own callback does end it.
	h.mu.Lock()
	current := h.awayGen
	h.mu.Unlock()
	h.awayGraceOver(current)
	if !h.unattended() {
		t.Fatal("the current grace period's timer did not take effect")
	}
	// ...but not while somebody is attached.
	c := h.NewSession()
	defer c.Close()
	h.mu.Lock()
	current = h.awayGen
	h.mu.Unlock()
	h.awayGraceOver(current)
	if h.unattended() {
		t.Fatal("unattended with a session attached")
	}
}
