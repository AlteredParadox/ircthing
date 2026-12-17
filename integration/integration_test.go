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

//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ircthing/internal/hub"
	"ircthing/internal/irc"
	"ircthing/internal/store"

	ircv4 "gopkg.in/irc.v4"
)

// TestConnectJoinMessage: the CLAUDE.md "connect, join" scenario — our
// stack connects, autojoins, exchanges messages with another user, and
// everything lands in the store and fans out to sessions.
func TestConnectJoinMessage(t *testing.T) {
	addr := startErgo(t)
	st, h := newStoreAndHub(t)
	s := startStack(t, st, h, irc.Config{
		Name: "ergo", Addr: addr, Nick: "webuser", Channels: []string{"#it"},
	})
	s.waitRegistered()
	s.waitJoined("webuser", "#it")

	buddy := dialRaw(t, addr, "buddy")
	buddy.send("JOIN #it")
	buddy.waitFor(func(m *ircv4.Message) bool { return m.Command == "JOIN" })
	// Wait until we see buddy's join before buddy speaks — otherwise the
	// message can race our own JOIN completing.
	s.waitEnvelope("event", func(d json.RawMessage) bool {
		var ev hub.EventData
		return json.Unmarshal(d, &ev) == nil && ev.Command == "JOIN" && ev.Sender == "buddy"
	})
	buddy.send("PRIVMSG #it :hello from buddy")

	// The message reaches sessions live and is persisted with ergo's
	// msgid + server-time.
	s.waitEnvelope("event", func(d json.RawMessage) bool {
		var ev hub.EventData
		return json.Unmarshal(d, &ev) == nil && strings.Contains(ev.Raw, "hello from buddy")
	})
	msgs := s.waitStored("ergo", "#it", func(m []store.Message) bool {
		return countContaining(m, "hello from buddy") == 1
	})
	for _, m := range msgs {
		if strings.Contains(m.Raw, "hello from buddy") && m.MsgID == "" {
			t.Fatalf("no msgid on persisted message: %q", m.Raw)
		}
	}

	// Sending from a hub session reaches buddy and persists exactly once
	// (echo-message: ergo reflects it; no local double).
	s.sess.Handle(context.Background(), envelope(t, "send", 1, hub.SendData{
		Network: "ergo", Target: "#it", Text: "hi buddy",
	}))
	buddy.waitFor(func(m *ircv4.Message) bool {
		return m.Command == "PRIVMSG" && strings.Contains(m.Trailing(), "hi buddy")
	})
	s.waitStored("ergo", "#it", func(m []store.Message) bool {
		return countContaining(m, "hi buddy") == 1
	})
	time.Sleep(300 * time.Millisecond) // a duplicate would need a beat to appear
	final := s.waitStored("ergo", "#it", func([]store.Message) bool { return true })
	if n := countContaining(final, "hi buddy"); n != 1 {
		t.Fatalf("own message persisted %d times", n)
	}
}

// TestSASL: register an account with services, then authenticate with
// SASL PLAIN. Registration completing at all proves SASL succeeded — the
// handshake fails closed when SASL is configured but not completed.
func TestSASL(t *testing.T) {
	addr := startErgo(t)

	reg := dialRaw(t, addr, "sasluser")
	reg.send("PRIVMSG NickServ :REGISTER sekrit-pw")
	reg.waitFor(func(m *ircv4.Message) bool { // ergo: "Account created"
		return m.Command == "NOTICE" && strings.Contains(strings.ToLower(m.Trailing()), "created")
	})
	reg.send("QUIT :done")

	st, h := newStoreAndHub(t)
	s := startStack(t, st, h, irc.Config{
		Name: "ergo", Addr: addr, Nick: "sasluser",
		SASL: &irc.SASLConfig{Login: "sasluser", Password: "sekrit-pw"},
	})
	s.waitRegistered()
}

// TestMonitorPresence: add a buddy to MONITOR and observe real
// online/offline transitions as they connect and quit (Ergo supports
// MONITOR).
func TestMonitorPresence(t *testing.T) {
	addr := startErgo(t)
	st, h := newStoreAndHub(t)
	s := startStack(t, st, h, irc.Config{Name: "ergo", Addr: addr, Nick: "webuser"})
	s.waitRegistered()

	// Monitor "pal" while they are offline -> a presence(false) push.
	s.sess.Handle(context.Background(), envelope(t, "monitor_add", 1, hub.MonitorReq{Network: "ergo", Nick: "pal"}))
	s.waitEnvelope("presence", func(d json.RawMessage) bool {
		var p hub.PresenceData
		return json.Unmarshal(d, &p) == nil && p.Nick == "pal" && !p.Online
	})

	// pal connects -> presence(true).
	pal := dialRaw(t, addr, "pal")
	s.waitEnvelope("presence", func(d json.RawMessage) bool {
		var p hub.PresenceData
		return json.Unmarshal(d, &p) == nil && p.Nick == "pal" && p.Online
	})

	// pal quits -> presence(false).
	pal.send("QUIT :bye")
	s.waitEnvelope("presence", func(d json.RawMessage) bool {
		var p hub.PresenceData
		return json.Unmarshal(d, &p) == nil && p.Nick == "pal" && !p.Online
	})
}

// TestNoImplicitNames: Ergo advertises no-implicit-names, so it sends no
// membership on JOIN. Our lazy fetch must still populate the members
// panel when a channel is viewed.
func TestNoImplicitNames(t *testing.T) {
	addr := startErgo(t)
	st, h := newStoreAndHub(t)
	s := startStack(t, st, h, irc.Config{
		Name: "ergo", Addr: addr, Nick: "webuser", Channels: []string{"#nin"},
	})
	s.waitRegistered()
	s.waitJoined("webuser", "#nin")

	// A second user joins so the roster has someone besides us.
	buddy := dialRaw(t, addr, "buddy")
	buddy.send("JOIN #nin")
	s.waitJoined("buddy", "#nin")

	// get_channel triggers the lazy NAMES; membership then populates.
	members := s.channelMembers("ergo", "#nin")
	have := strings.Join(members, ",")
	if !strings.Contains(have, "webuser") || !strings.Contains(have, "buddy") {
		t.Fatalf("members = %v, want webuser and buddy", members)
	}
}

// TestReadMarkerMultiDevice: two ircthing instances ("devices") logged
// into the same account; reading on one device moves the marker on the
// other via draft/read-marker.
func TestReadMarkerMultiDevice(t *testing.T) {
	addr := startErgo(t)

	reg := dialRaw(t, addr, "shared")
	reg.send("PRIVMSG NickServ :REGISTER sekrit-pw")
	reg.waitFor(func(m *ircv4.Message) bool {
		return m.Command == "NOTICE" && strings.Contains(strings.ToLower(m.Trailing()), "created")
	})
	reg.send("QUIT :done")

	sasl := &irc.SASLConfig{Login: "shared", Password: "sekrit-pw"}
	stA, hA := newStoreAndHub(t)
	devA := startStack(t, stA, hA, irc.Config{
		Name: "ergo", Addr: addr, Nick: "shared", SASL: sasl, Channels: []string{"#rm"},
	})
	devA.waitRegistered()
	stB, hB := newStoreAndHub(t)
	devB := startStack(t, stB, hB, irc.Config{
		Name: "ergo", Addr: addr, Nick: "shared", SASL: sasl, Channels: []string{"#rm"},
	})
	devB.waitRegistered()

	// Device A marks #rm read; device B's session learns the position.
	markTime := time.Now().Add(-time.Minute).Truncate(time.Millisecond)
	devA.sess.Handle(context.Background(), envelope(t, "set_read_marker", 1, hub.SetMarkerData{
		Network: "ergo", Buffer: "#rm", Time: markTime.UnixMilli(),
	}))
	got := devB.waitEnvelope("read_marker", func(d json.RawMessage) bool {
		var md hub.MarkerData
		return json.Unmarshal(d, &md) == nil && md.Buffer == "#rm" && md.Time == markTime.UnixMilli()
	})
	_ = got

	// And device B's own store agrees.
	deadline := time.Now().Add(testTimeout)
	for {
		m, err := stB.ReadMarker(context.Background(), "ergo", "#rm")
		if err != nil {
			t.Fatal(err)
		}
		if m.UnixMilli() == markTime.UnixMilli() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("device B marker = %v, want %v", m, markTime)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestChathistoryReconnectReplay: the CLAUDE.md "chathistory,
// reconnect-replay" scenario — messages sent while we are offline are
// backfilled into the store on reconnect, without duplicating what we
// already had.
func TestChathistoryReconnectReplay(t *testing.T) {
	addr := startErgo(t)
	st, h := newStoreAndHub(t)

	s1 := startStack(t, st, h, irc.Config{
		Name: "ergo", Addr: addr, Nick: "webuser", Channels: []string{"#hist"},
	})
	s1.waitRegistered()
	s1.waitJoined("webuser", "#hist")

	buddy := dialRaw(t, addr, "buddy")
	buddy.send("JOIN #hist")
	s1.waitEnvelope("event", func(d json.RawMessage) bool {
		var ev hub.EventData
		return json.Unmarshal(d, &ev) == nil && ev.Command == "JOIN" && ev.Sender == "buddy"
	})
	buddy.send("PRIVMSG #hist :m1 before disconnect")
	s1.waitStored("ergo", "#hist", func(m []store.Message) bool {
		return countContaining(m, "m1 before disconnect") == 1
	})
	s1.stop()

	// While we are gone, history accumulates server-side.
	buddy.send("PRIVMSG #hist :m2 while offline")
	buddy.send("PRIVMSG #hist :m3 while offline")
	time.Sleep(200 * time.Millisecond)

	// Reconnect: JOIN triggers CHATHISTORY AFTER from the newest stored
	// timestamp, and the replay fills the gap.
	s2 := startStack(t, st, h, irc.Config{
		Name: "ergo", Addr: addr, Nick: "webuser", Channels: []string{"#hist"},
	})
	s2.waitRegistered()
	msgs := s2.waitStored("ergo", "#hist", func(m []store.Message) bool {
		return countContaining(m, "m2 while offline") == 1 && countContaining(m, "m3 while offline") == 1
	})

	// No duplicates, and chronological order survived.
	if n := countContaining(msgs, "m1 before disconnect"); n != 1 {
		t.Fatalf("m1 stored %d times", n)
	}
	idx := func(sub string) int {
		for i, m := range msgs {
			if strings.Contains(m.Raw, sub) {
				return i
			}
		}
		return -1
	}
	if !(idx("m1 before") < idx("m2 while") && idx("m2 while") < idx("m3 while")) {
		t.Fatalf("order wrong: %v", rawsOf(msgs))
	}

	// Idempotence under a second reconnect: the same window replays and
	// deduplicates by msgid.
	s2.stop()
	s3 := startStack(t, st, h, irc.Config{
		Name: "ergo", Addr: addr, Nick: "webuser", Channels: []string{"#hist"},
	})
	s3.waitRegistered()
	s3.waitStored("ergo", "#hist", func(m []store.Message) bool {
		// Four JOINs: s1, buddy, s2, s3 — proves s3's flow completed.
		return countContaining(m, "JOIN #hist") >= 4
	})
	final := s3.waitStored("ergo", "#hist", func([]store.Message) bool { return true })
	for _, sub := range []string{"m1 before", "m2 while", "m3 while"} {
		if n := countContaining(final, sub); n != 1 {
			t.Fatalf("%q stored %d times after re-replay", sub, n)
		}
	}
}

// TestChathistoryPaginatedBackfill: with Ergo's page limit at 10
// (chathistory-maxmessages in the test config), a 25-message gap needs
// three CHATHISTORY rounds — the hub keeps paging while replay batches
// come back full.
func TestChathistoryPaginatedBackfill(t *testing.T) {
	addr := startErgo(t)
	st, h := newStoreAndHub(t)

	s1 := startStack(t, st, h, irc.Config{
		Name: "ergo", Addr: addr, Nick: "webuser", Channels: []string{"#page"},
	})
	s1.waitRegistered()
	s1.waitJoined("webuser", "#page")

	pal := dialRaw(t, addr, "pager")
	pal.send("JOIN #page")
	s1.waitEnvelope("event", func(d json.RawMessage) bool {
		var ev hub.EventData
		return json.Unmarshal(d, &ev) == nil && ev.Command == "JOIN" && ev.Sender == "pager"
	})
	pal.send("PRIVMSG #page :seed message")
	s1.waitStored("ergo", "#page", func(m []store.Message) bool {
		return countContaining(m, "seed message") == 1
	})
	s1.stop()

	// 25 messages accumulate while we are gone — 2.5 server pages.
	for i := 0; i < 25; i++ {
		pal.send(fmt.Sprintf("PRIVMSG #page :offline %02d", i))
	}
	time.Sleep(300 * time.Millisecond)

	s2 := startStack(t, st, h, irc.Config{
		Name: "ergo", Addr: addr, Nick: "webuser", Channels: []string{"#page"},
	})
	s2.waitRegistered()
	msgs := s2.waitStored("ergo", "#page", func(m []store.Message) bool {
		return countContaining(m, "offline ") == 25
	})

	// Every message exactly once, in order.
	prev := -1
	for _, m := range msgs {
		if i := strings.Index(m.Raw, "offline "); i != -1 {
			n, err := strconv.Atoi(m.Raw[i+8 : i+10])
			if err != nil {
				t.Fatalf("bad replay line %q", m.Raw)
			}
			if n != prev+1 {
				t.Fatalf("out of order or duplicated: %d after %d\n%v", n, prev, rawsOf(msgs))
			}
			prev = n
		}
	}
	if prev != 24 {
		t.Fatalf("last replayed = %d, want 24", prev)
	}
}

// TestWHOXAccountDiscovery: a member who is authenticated and away
// BEFORE we join is discovered through the WHOX query issued after
// NAMES — neither fact is visible in NAMES, and the notify caps only
// report changes. Ergo advertises WHOX.
func TestWHOXAccountDiscovery(t *testing.T) {
	addr := startErgo(t)

	pal := dialRaw(t, addr, "whoxpal")
	pal.send("PRIVMSG NickServ :REGISTER whox-pw")
	pal.waitFor(func(m *ircv4.Message) bool {
		return m.Command == "NOTICE" && strings.Contains(strings.ToLower(m.Trailing()), "created")
	})
	pal.send("JOIN #wx")
	pal.send("AWAY :brb")
	pal.waitFor(func(m *ircv4.Message) bool { return m.Command == "306" }) // marked away

	st, h := newStoreAndHub(t)
	s := startStack(t, st, h, irc.Config{
		Name: "ergo", Addr: addr, Nick: "webuser", Channels: []string{"#wx"},
	})
	s.waitRegistered()

	deadline := time.Now().Add(testTimeout)
	for {
		for _, m := range s.channelRoster("ergo", "#wx") {
			if m.Nick == "whoxpal" && m.Away && m.Account == "whoxpal" {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("whoxpal never showed away+account: %+v", s.channelRoster("ergo", "#wx"))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestBotModeDiscovery: a +B user already in the channel is flagged as a
// bot via the WHOX flags (ISUPPORT BOT letter).
func TestBotModeDiscovery(t *testing.T) {
	addr := startErgo(t)

	pal := dialRaw(t, addr, "beepboop")
	pal.send("MODE beepboop +B")
	pal.waitFor(func(m *ircv4.Message) bool { return m.Command == "MODE" })
	pal.send("JOIN #bots")

	st, h := newStoreAndHub(t)
	s := startStack(t, st, h, irc.Config{
		Name: "ergo", Addr: addr, Nick: "webuser", Channels: []string{"#bots"},
	})
	s.waitRegistered()

	deadline := time.Now().Add(testTimeout)
	for {
		for _, m := range s.channelRoster("ergo", "#bots") {
			if m.Nick == "beepboop" && m.Bot {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("beepboop never flagged as bot: %+v", s.channelRoster("ergo", "#bots"))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestQuitNickInScrollback: membership churn lands in channel history —
// QUIT and NICK carry no channel, so the manager+hub fan them out to the
// shared channels.
func TestQuitNickInScrollback(t *testing.T) {
	addr := startErgo(t)
	st, h := newStoreAndHub(t)
	s := startStack(t, st, h, irc.Config{
		Name: "ergo", Addr: addr, Nick: "webuser", Channels: []string{"#churn"},
	})
	s.waitRegistered()
	s.waitJoined("webuser", "#churn")

	pal := dialRaw(t, addr, "churnpal")
	pal.send("JOIN #churn")
	s.waitJoined("churnpal", "#churn")

	pal.send("NICK churnpal2")
	s.waitStored("ergo", "#churn", func(m []store.Message) bool {
		return countContaining(m, "NICK churnpal2") == 1
	})

	pal.send("QUIT :off to lunch")
	msgs := s.waitStored("ergo", "#churn", func(m []store.Message) bool {
		return countContaining(m, "QUIT") == 1
	})
	if countContaining(msgs, "off to lunch") != 1 {
		t.Fatalf("quit reason missing: %v", rawsOf(msgs))
	}
	// The rename came from the new nick's prefix.
	for _, m := range msgs {
		if strings.Contains(m.Raw, "QUIT") && !strings.Contains(m.Raw, "churnpal2") {
			t.Fatalf("QUIT from unexpected prefix: %q", m.Raw)
		}
	}
}

// TestPreAway: what "AWAY *" (draft/pre-away) does is the server's call. On
// Ergo it only shows for an always-on account with auto-away: such an
// account is away while it has no present session, and a session that says
// "AWAY *" does not count as present. So our connection, made while nobody
// is attached, must leave the account away — the AWAY has to arrive before
// registration completes, or attaching would flip it to present — and the
// status must then follow attendance.
func TestPreAway(t *testing.T) {
	addr := startErgo(t)

	reg := dialRaw(t, addr, "awayuser")
	ns := func(cmd, wantInReply string) {
		t.Helper()
		reg.send("PRIVMSG NickServ :" + cmd)
		reg.waitFor(func(m *ircv4.Message) bool {
			return m.Command == "NOTICE" && strings.Contains(strings.ToLower(m.Trailing()), wantInReply)
		})
	}
	ns("REGISTER sekrit-pw", "created")
	ns("SET always-on true", "always-on")
	ns("SET auto-away true", "auto-away")
	reg.send("QUIT :done")

	st, h := newStoreAndHub(t)
	var unattended atomic.Bool
	unattended.Store(true)
	s := startStack(t, st, h, irc.Config{
		Name: "ergo", Addr: addr, Nick: "awayuser",
		SASL:       &irc.SASLConfig{Login: "awayuser", Password: "sekrit-pw"},
		Unattended: unattended.Load,
	})
	s.waitRegistered()

	pal := dialRaw(t, addr, "pal")
	// away asks the server what it tells others about us.
	away := func() bool {
		pal.send("WHOIS awayuser")
		isAway := false
		pal.waitFor(func(m *ircv4.Message) bool {
			if m.Command == "301" {
				isAway = true
			}
			return m.Command == "318"
		})
		return isAway
	}
	expect := func(want bool, what string) {
		t.Helper()
		deadline := time.Now().Add(testTimeout)
		for away() != want {
			if time.Now().After(deadline) {
				t.Fatalf("%s: away = %v, want %v", what, !want, want)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	// Still away although our session is attached to the account. Give a
	// wrongly "present" status time to show before trusting the answer.
	time.Sleep(300 * time.Millisecond)
	if !away() {
		t.Fatal("connected unattended, yet the account shows as present")
	}

	// Somebody attaches; then the last browser goes again. (SetAutoAway is
	// what makes the hub pass the change on to its connections here.)
	unattended.Store(false)
	if err := h.SetAutoAway(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	expect(false, "a browser attached")
	unattended.Store(true)
	if err := h.SetAutoAway(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	expect(true, "the last browser left")
}

// TestAccountRegistration: the "Register account" dialog's requests against
// a real server (draft/account-registration, which Ergo offers). The account
// registered with REGISTER must then be good for a SASL login — which is
// what the dialog fills into the network form.
func TestAccountRegistration(t *testing.T) {
	addr := startErgo(t)
	st, h := newStoreAndHub(t)
	s := startStack(t, st, h, irc.Config{Name: "ergo", Addr: addr, Nick: "newcomer"})
	s.waitRegistered()

	s.sess.Handle(context.Background(), envelope(t, "register_account", 1, hub.RegisterAccountReq{
		Network: "ergo", Password: "sekrit-pw-2",
	}))
	got := s.waitEnvelope("account_registration", func(d json.RawMessage) bool { return true })
	var res hub.AccountRegistrationData
	if err := json.Unmarshal(got.Data, &res); err != nil {
		t.Fatal(err)
	}
	if res.Step != "register" || res.Result != "success" || !strings.EqualFold(res.Account, "newcomer") {
		t.Fatalf("registration answer = %+v, want success for newcomer", res)
	}

	// A second registration of the same account is refused, and says so.
	s.sess.Handle(context.Background(), envelope(t, "register_account", 2, hub.RegisterAccountReq{
		Network: "ergo", Password: "another-pw",
	}))
	got = s.waitEnvelope("account_registration", func(d json.RawMessage) bool { return true })
	if err := json.Unmarshal(got.Data, &res); err != nil {
		t.Fatal(err)
	}
	if res.Result != "failed" || res.Code == "" {
		t.Fatalf("second registration answer = %+v, want a failure with a code", res)
	}
	s.stop()

	// The credentials work for SASL on a fresh connection.
	st2, h2 := newStoreAndHub(t)
	s2 := startStack(t, st2, h2, irc.Config{
		Name: "ergo", Addr: addr, Nick: "newcomer",
		SASL: &irc.SASLConfig{Login: res.Account, Password: "sekrit-pw-2"},
	})
	s2.waitRegistered()
}

// TestMetadataDisplayNameAndAvatar: someone we share a channel with sets a
// display name and an avatar (draft/metadata-2, which Ergo offers); both
// must reach the member list — values set before we could see them (sent
// when they join) and changes afterwards — and clearing one removes it.
func TestMetadataDisplayNameAndAvatar(t *testing.T) {
	addr := startErgo(t)

	// Someone who is in the channel, with a display name, before we arrive.
	early := dialRaw(t, addr, "early")
	early.send("CAP REQ :draft/metadata-2")
	early.waitFor(func(m *ircv4.Message) bool { return m.Command == "CAP" && m.Param(1) == "ACK" })
	early.send("METADATA * SET display-name :Early Bird")
	early.waitFor(func(m *ircv4.Message) bool { return m.Command == "761" && m.Param(2) == "display-name" })
	early.send("JOIN #meta")
	early.waitFor(func(m *ircv4.Message) bool { return m.Command == "JOIN" })
	// Keep the idle client alive (and its socket drained) while the test runs.
	go func() {
		for {
			early.c.SetReadDeadline(time.Now().Add(testTimeout))
			m, err := early.r.ReadMessage()
			if err != nil {
				return
			}
			if m.Command == "PING" {
				early.send("PONG :" + m.Trailing())
			}
		}
	}()

	st, h := newStoreAndHub(t)
	s := startStack(t, st, h, irc.Config{
		Name: "ergo", Addr: addr, Nick: "webuser", Channels: []string{"#meta"},
	})
	s.waitRegistered()
	s.waitJoined("webuser", "#meta")

	pal := dialRaw(t, addr, "pal")
	pal.send("CAP REQ :draft/metadata-2")
	pal.waitFor(func(m *ircv4.Message) bool { return m.Command == "CAP" && m.Param(1) == "ACK" })
	pal.send("METADATA * SET display-name :Pal the Friendly")
	pal.waitFor(func(m *ircv4.Message) bool { return m.Command == "761" && m.Param(2) == "display-name" })
	pal.send("JOIN #meta")
	pal.waitFor(func(m *ircv4.Message) bool { return m.Command == "JOIN" })

	memberNamed := func(nick string) hub.MemberData {
		for _, m := range s.channelRoster("ergo", "#meta") {
			if m.Nick == nick {
				return m
			}
		}
		return hub.MemberData{}
	}
	expectOf := func(nick, what string, ok func(hub.MemberData) bool) {
		t.Helper()
		deadline := time.Now().Add(testTimeout)
		for {
			m := memberNamed(nick)
			if ok(m) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %s in the roster is %+v", what, nick, m)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	expect := func(what string, ok func(hub.MemberData) bool) {
		t.Helper()
		expectOf("pal", what, ok)
	}
	// The one who was there before us: known once the member list is (the
	// roster is fetched lazily under no-implicit-names, on the first look).
	expectOf("early", "display name of someone already in the channel", func(m hub.MemberData) bool { return m.DisplayName == "Early Bird" })
	expect("display name set before joining", func(m hub.MemberData) bool { return m.DisplayName == "Pal the Friendly" })

	pal.send("METADATA * SET avatar :https://example.org/avatars/pal-{size}.png")
	expect("avatar set while we watch", func(m hub.MemberData) bool {
		return strings.HasPrefix(m.Avatar, "https://example.org/avatars/pal-") && !strings.Contains(m.Avatar, "{size}")
	})
	pal.send("METADATA * SET display-name")
	expect("display name cleared", func(m hub.MemberData) bool { return m.Nick == "pal" && m.DisplayName == "" && m.Avatar != "" })
}
