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
	"testing"
	"time"

	"ircthing/internal/irc"

	ircv4 "gopkg.in/irc.v4"
)

func regHarness(t *testing.T, caps map[string]bool, capVal string) (*Hub, *fakeConn, *Session, func(string)) {
	t.Helper()
	h := newTestHub(t)
	conn := &fakeConn{
		ch: make(chan irc.Event, 8), name: "libera", nick: "AlteredParadox",
		caps: caps, capVals: map[string]string{accountRegistrationCap: capVal},
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go h.Run(ctx, conn)
	waitForNetwork(t, h, "libera")
	s := h.NewSession()
	t.Cleanup(s.Close)
	feed := func(line string) {
		conn.ch <- irc.Event{Network: "libera", Kind: irc.EventMessage, Msg: ircv4.MustParseMessage(line), Time: time.Now()}
	}
	return h, conn, s, feed
}

// The capability's value says what registration needs; unknown keys and
// stray values are ignored.
func TestRegistrationInfo(t *testing.T) {
	c := &fakeConn{caps: map[string]bool{}, capVals: map[string]string{}}
	if registrationInfo(c) != nil {
		t.Fatal("registration offered without the capability")
	}
	c.caps[accountRegistrationCap] = true
	if got := registrationInfo(c); got == nil || *got != (RegistrationInfo{}) {
		t.Fatalf("no value: %+v, want an empty offer", got)
	}
	c.capVals[accountRegistrationCap] = "before-connect,custom-account-name=ignored,email-required,min-password-length=8,max-password-length=300,future-key=x,min-password-length"
	want := RegistrationInfo{CustomName: true, EmailRequired: true, MaxPassword: 300}
	// The repeated, valueless min-password-length wins the last word here;
	// "Keys specified in this document MUST only occur at most once", so
	// what a malformed value yields only has to be harmless.
	if got := registrationInfo(c); got == nil || got.CustomName != want.CustomName || got.EmailRequired != want.EmailRequired || got.MaxPassword != want.MaxPassword {
		t.Fatalf("parsed %+v, want at least %+v", got, want)
	}
	c.capVals[accountRegistrationCap] = "min-password-length=-3,max-password-length=abc"
	if got := registrationInfo(c); got.MinPassword != 0 || got.MaxPassword != 0 {
		t.Fatalf("nonsense lengths parsed as %+v", got)
	}
}

// register_account and verify_account put exactly REGISTER / VERIFY on the
// wire, with "*" for "my nick" and "no email", and refuse what would not
// survive as a command.
func TestRegisterAndVerifyRequests(t *testing.T) {
	_, conn, s, _ := regHarness(t, map[string]bool{accountRegistrationCap: true}, "")
	ctx := context.Background()
	last := func() string {
		t.Helper()
		sent := conn.sentMsgs()
		if len(sent) == 0 {
			t.Fatal("nothing sent")
		}
		return sent[len(sent)-1].String()
	}

	h := s.hub
	// Each request below stands for a separate exchange: its answer is
	// taken as given, which frees the network's one slot.
	answered := func() {
		h.mu.Lock()
		delete(h.regPending, "libera")
		h.mu.Unlock()
	}
	s.Handle(ctx, request(t, "register_account", 1, RegisterAccountReq{Network: "libera", Password: "correct horse battery"}))
	recv(t, s, "ok")
	answered()
	if got := last(); got != "REGISTER * * :correct horse battery" {
		t.Fatalf("sent %q", got)
	}
	s.Handle(ctx, request(t, "register_account", 2, RegisterAccountReq{Network: "libera", Account: "tester", Email: "t@example.org", Password: "hunter2"}))
	recv(t, s, "ok")
	if got := last(); got != "REGISTER tester t@example.org hunter2" {
		t.Fatalf("sent %q", got)
	}
	answered()
	s.Handle(ctx, request(t, "verify_account", 3, VerifyAccountReq{Network: "libera", Account: "tester", Code: "39gvc"}))
	recv(t, s, "ok")
	if got := last(); got != "VERIFY tester 39gvc" {
		t.Fatalf("sent %q", got)
	}
	// Unanswered, a second request is refused — from the same session too:
	// a dialog reopened with another password must not take the first
	// request's answer for its own.
	s.Handle(ctx, request(t, "register_account", 4, RegisterAccountReq{Network: "libera", Password: "another"}))
	if e := decode[ErrorData](t, recv(t, s, "error")); e.Code != "busy" {
		t.Fatalf("second request while one is outstanding: %+v, want busy", e)
	}
	answered()

	before := len(conn.sentMsgs())
	for i, bad := range []any{
		RegisterAccountReq{Network: "libera"},                                         // no password
		RegisterAccountReq{Network: "libera", Account: "two words", Password: "x"},    // a space in a middle parameter
		RegisterAccountReq{Network: "libera", Email: ":colon@example", Password: "x"}, // would become the trailing parameter
		RegisterAccountReq{Network: "libera", Password: "line\nbreak"},
		RegisterAccountReq{Network: "libera", Password: strings.Repeat("x", maxRegistrationField+1)},
	} {
		s.Handle(ctx, request(t, "register_account", int64(10+i), bad))
		if e := decode[ErrorData](t, recv(t, s, "error")); e.Code != "bad_request" {
			t.Fatalf("bad request %d: error %+v", i, e)
		}
	}
	s.Handle(ctx, request(t, "verify_account", 20, VerifyAccountReq{Network: "libera", Code: "has space"}))
	recv(t, s, "error")
	if got := len(conn.sentMsgs()); got != before {
		t.Fatalf("%d command(s) sent for refused requests", got-before)
	}

	// A send failure is reported without the command (it holds the password).
	conn.mu.Lock()
	conn.sendErr = irc.ErrSendQueueFull
	conn.mu.Unlock()
	s.Handle(ctx, request(t, "register_account", 30, RegisterAccountReq{Network: "libera", Password: "s3cret-pw"}))
	if e := decode[ErrorData](t, recv(t, s, "error")); e.Code != "send_failed" || strings.Contains(e.Message, "s3cret") {
		t.Fatalf("send failure: %+v", e)
	}
}

// The encryption check is made again where the command is queued: a request
// that passed the first look can reach the send after the connection has
// been replaced by an unencrypted one.
func TestRegisterIsRefusedAtTheSendToo(t *testing.T) {
	_, conn, s, _ := regHarness(t, map[string]bool{accountRegistrationCap: true}, "")
	c := &secureThenNot{fakeConn: conn}
	s.sendRegistration(1, c, &ircv4.Message{Command: "REGISTER", Params: []string{"*", "*", "s3cret"}})
	if e := decode[ErrorData](t, recv(t, s, "error")); e.Code != "unavailable" || strings.Contains(e.Message, "s3cret") {
		t.Fatalf("error = %+v", e)
	}
	if len(conn.sentMsgs()) != 0 {
		t.Fatal("REGISTER reached a plaintext connection")
	}
	// The refused request does not hold the slot.
	if s.hub.claimRegistration("libera", pendingRegistration{s: s, step: "register"}) == 0 {
		t.Fatal("a refused request kept the network's slot")
	}
}

// secureThenNot looks encrypted to a caller that asks, and is not by the
// time the command is queued.
type secureThenNot struct{ *fakeConn }

func (c *secureThenNot) Secure() bool                              { return true }
func (c *secureThenNot) SendSecret(*ircv4.Message) (uint64, error) { return 1, irc.ErrInsecure }

// REGISTER carries a password: over a plaintext connection it is neither
// offered nor sent, whatever the capability says.
func TestRegisterNeedsAnEncryptedConnection(t *testing.T) {
	_, conn, s, _ := regHarness(t, map[string]bool{accountRegistrationCap: true}, "")
	conn.plaintext = true
	if registrationInfo(conn) != nil {
		t.Fatal("registration offered over a plaintext connection")
	}
	s.Handle(context.Background(), request(t, "register_account", 1, RegisterAccountReq{Network: "libera", Password: "s3cret"}))
	if e := decode[ErrorData](t, recv(t, s, "error")); e.Code != "unavailable" || !strings.Contains(e.Message, "TLS") {
		t.Fatalf("error = %+v", e)
	}
	if len(conn.sentMsgs()) != 0 {
		t.Fatal("REGISTER sent over a plaintext connection")
	}
}

// Without the capability the request is refused, and the network info
// offers no registration.
func TestRegisterNeedsTheCapability(t *testing.T) {
	_, conn, s, _ := regHarness(t, map[string]bool{}, "")
	s.Handle(context.Background(), request(t, "register_account", 1, RegisterAccountReq{Network: "libera", Password: "x"}))
	if e := decode[ErrorData](t, recv(t, s, "error")); e.Code != "unavailable" {
		t.Fatalf("error = %+v", e)
	}
	if len(conn.sentMsgs()) != 0 {
		t.Fatal("REGISTER sent without the capability")
	}
}

// The server's answer goes to the session that asked, and only to it; a
// FAIL is still shown as a server-buffer line to everyone. Only one request
// may be outstanding per network: the answers do not say who asked.
func TestRegistrationAnswersGoToTheRequester(t *testing.T) {
	h, conn, s, feed := regHarness(t, map[string]bool{accountRegistrationCap: true}, "")
	other := h.NewSession()
	defer other.Close()
	ctx := context.Background()
	ask := func(seq int64) {
		t.Helper()
		s.Handle(ctx, request(t, "register_account", seq, RegisterAccountReq{Network: "libera", Password: "hunter2"}))
		recv(t, s, "ok")
	}
	askFor := func(seq int64, line string) {
		t.Helper()
		if strings.Contains(line, " VERIFY ") {
			s.Handle(ctx, request(t, "verify_account", seq, VerifyAccountReq{Network: "libera", Code: "c0de"}))
			recv(t, s, "ok")
			return
		}
		ask(seq)
	}
	for i, tc := range []struct {
		line string
		want AccountRegistrationData
	}{
		{":srv REGISTER SUCCESS tester :Account successfully registered",
			AccountRegistrationData{Network: "libera", Step: "register", Result: "success", Account: "tester", Message: "Account successfully registered"}},
		{":srv REGISTER VERIFICATION_REQUIRED tester :Check your email for a code",
			AccountRegistrationData{Network: "libera", Step: "register", Result: "verification_required", Account: "tester", Message: "Check your email for a code"}},
		{":srv VERIFY SUCCESS tester :Account successfully registered",
			AccountRegistrationData{Network: "libera", Step: "verify", Result: "success", Account: "tester", Message: "Account successfully registered"}},
		{":srv FAIL REGISTER ACCOUNT_EXISTS tester :Account already exists",
			AccountRegistrationData{Network: "libera", Step: "register", Result: "failed", Code: "ACCOUNT_EXISTS", Account: "tester", Message: "Account already exists"}},
		{":srv FAIL VERIFY INVALID_CODE tester :Invalid verification code",
			AccountRegistrationData{Network: "libera", Step: "verify", Result: "failed", Code: "INVALID_CODE", Account: "tester", Message: "Invalid verification code"}},
		{":srv FAIL REGISTER TEMPORARILY_UNAVAILABLE :Try again later",
			AccountRegistrationData{Network: "libera", Step: "register", Result: "failed", Code: "TEMPORARILY_UNAVAILABLE", Message: "Try again later"}},
	} {
		askFor(int64(100+i), tc.line)
		feed(tc.line)
		// Nothing but the answer reaches the requester: a failure is not
		// also a line of the server buffer (recv fails on any other type).
		if got := decode[AccountRegistrationData](t, recv(t, s, "account_registration")); got != tc.want {
			t.Errorf("%s:\n got %+v\nwant %+v", tc.line, got, tc.want)
		}
	}

	// While one session waits, another's request is refused rather than
	// left to take the first answer for its own.
	ask(200)
	other.Handle(ctx, request(t, "register_account", 1, RegisterAccountReq{Network: "libera", Password: "other-pw"}))
	if e := decode[ErrorData](t, recv(t, other, "error")); e.Code != "busy" {
		t.Fatalf("second session's request: %+v, want busy", e)
	}
	// An answer to something else — a VERIFY nobody on this network is
	// waiting for, a late reply about another account — is not taken for
	// the answer, and does not free the slot.
	feed(":srv VERIFY SUCCESS tester :late answer to an earlier exchange")
	feed(":srv FAIL VERIFY INVALID_CODE tester :ditto")
	other.Handle(ctx, request(t, "register_account", 3, RegisterAccountReq{Network: "libera", Password: "other-pw"}))
	if e := decode[ErrorData](t, recv(t, other, "error")); e.Code != "busy" {
		t.Fatalf("after an unrelated answer the slot was freed: %+v", e)
	}
	feed(":srv REGISTER SUCCESS tester :done")
	if got := decode[AccountRegistrationData](t, recv(t, s, "account_registration")); got.Result != "success" || got.Message != "done" {
		t.Fatalf("the requester's answer: %+v", got)
	}

	// The other session never saw an answer; and one nobody is waiting for
	// is not delivered to anyone.
	feed(":srv REGISTER SUCCESS stray :nobody asked")
	feed(":srv FAIL JOIN CHANNEL_RENAMED #a #b :moved") // not an answer at all
	for {
		select {
		case queued := <-other.Outbound():
			var env Envelope
			if err := json.Unmarshal(queued.Data, &env); err != nil {
				t.Fatal(err)
			}
			queued.Release()
			if env.Type == "account_registration" {
				t.Fatal("a session that did not ask received a registration answer")
			}
			continue
		case <-time.After(100 * time.Millisecond):
		}
		break
	}
	// Once answered, the slot is free again.
	other.Handle(ctx, request(t, "register_account", 2, RegisterAccountReq{Network: "libera", Account: "wanted", Password: "other-pw"}))
	recv(t, other, "ok", "server_info")
	// An answer naming a different account is not this request's.
	feed(":srv REGISTER SUCCESS someoneelse :not yours")
	s.Handle(ctx, request(t, "register_account", 300, RegisterAccountReq{Network: "libera", Password: "x"}))
	if e := decode[ErrorData](t, recv(t, s, "error", "server_info")); e.Code != "busy" {
		t.Fatalf("an answer for another account freed the slot: %+v", e)
	}
	// The slot has no time limit, but a new connection frees it: what was
	// asked on the old one will not be answered. The announcement of a
	// connection attempt clears only reservations sent on an EARLIER one —
	// it can arrive after the new connection is up and a fresh request has
	// already gone out on it.
	h.clearRegistration("libera", conn.ConnGeneration()) // the announcement of THIS connection, arriving late
	s.Handle(ctx, request(t, "register_account", 301, RegisterAccountReq{Network: "libera", Password: "x"}))
	if e := decode[ErrorData](t, recv(t, s, "error", "server_info")); e.Code != "busy" {
		t.Fatalf("a late announcement of the same connection freed its own reservation: %+v", e)
	}
	conn.connGen.Add(1) // the connection is replaced
	h.clearRegistration("libera", conn.ConnGeneration())
	s.Handle(ctx, request(t, "register_account", 302, RegisterAccountReq{Network: "libera", Password: "x"}))
	recv(t, s, "ok", "server_info")
}

// A reconnect handled between the send and the stamp must not leave a
// reservation of the OLD connection holding the slot: the comparison and
// the stamp are one step, and a stale generation is released, not recorded.
// A connection object that goes away (network stopped or replaced by a
// saved edit) takes its reservation with it.
func TestRegistrationReservationAndConnectionChanges(t *testing.T) {
	h, conn, s, _ := regHarness(t, map[string]bool{accountRegistrationCap: true}, "")
	id := h.claimRegistration("libera", pendingRegistration{s: s, step: "register"})
	if id == 0 {
		t.Fatal("could not claim a free slot")
	}
	sentOn := conn.ConnGeneration()
	// The reconnect is announced and handled BEFORE the stamp: the
	// reservation is unstamped, so the clear leaves it...
	conn.connGen.Add(1)
	h.clearRegistration("libera", conn.ConnGeneration())
	// ...and the stamp, finding the connection changed, releases it.
	if h.sentRegistration("libera", id, sentOn, conn.ConnGeneration) {
		t.Fatal("a reservation sent on a replaced connection was recorded")
	}
	if h.claimRegistration("libera", pendingRegistration{s: s, step: "register"}) == 0 {
		t.Fatal("the slot stayed busy on the new connection")
	}

	// The network's connection object goes away: so does what was pending.
	h2, _, s2, _ := regHarness(t, map[string]bool{accountRegistrationCap: true}, "")
	ctx, cancel := context.WithCancel(context.Background())
	gone := &fakeConn{ch: make(chan irc.Event), name: "oftc", nick: "AlteredParadox"}
	done := make(chan struct{})
	go func() { h2.Run(ctx, gone); close(done) }()
	waitForNetwork(t, h2, "oftc")
	if h2.claimRegistration("oftc", pendingRegistration{s: s2, step: "register"}) == 0 {
		t.Fatal("claim failed")
	}
	cancel()
	<-done
	if h2.claimRegistration("oftc", pendingRegistration{s: s2, step: "register"}) == 0 {
		t.Fatal("a stopped network's reservation outlived its connection")
	}
}

// A fast server: its answer is already at the hub when the sender returns
// from queueing the command. The answer must wait for the request to be
// finalised and acknowledged — the requester sees "ok" and then the result,
// never a send failure for a registration that succeeded, never the result
// ahead of the acknowledgment.
func TestRegistrationAnswerWaitsForTheAcknowledgment(t *testing.T) {
	h, conn, s, _ := regHarness(t, map[string]bool{accountRegistrationCap: true}, "")
	delivered := make(chan struct{})
	c := &answersAtOnce{fakeConn: conn, answer: func() {
		go func() {
			h.relayRegistration(irc.Event{Network: "libera", Kind: irc.EventMessage,
				Msg: ircv4.MustParseMessage(":srv REGISTER SUCCESS AlteredParadox :Account successfully registered")})
			close(delivered)
		}()
		time.Sleep(30 * time.Millisecond) // the answer is at the hub before the sender carries on
	}}
	s.sendRegistration(1, c, &ircv4.Message{Command: "REGISTER", Params: []string{"*", "*", "hunter2"}})
	<-delivered
	recv(t, s, "ok") // fails on anything else arriving first
	if got := decode[AccountRegistrationData](t, recv(t, s, "account_registration")); got.Result != "success" {
		t.Fatalf("answer = %+v", got)
	}
	// And the slot is free again.
	if h.claimRegistration("libera", pendingRegistration{s: s, step: "register"}) == 0 {
		t.Fatal("the answered request still holds the slot")
	}
}

// answersAtOnce is a connection whose server has answered by the time
// SendSecret returns.
type answersAtOnce struct {
	*fakeConn
	answer func()
}

func (c *answersAtOnce) SendSecret(m *ircv4.Message) (uint64, error) {
	gen, err := c.fakeConn.SendSecret(m)
	c.answer()
	return gen, err
}

// When the connection a request went out on is replaced, the hub drops the
// reservation — and says so to the session that owned it. Otherwise the
// dialog would keep the exchange, and the password it sent, as still owed.
func TestLostRegistrationIsReportedToItsOwner(t *testing.T) {
	h, conn, s, _ := regHarness(t, map[string]bool{accountRegistrationCap: true}, "")
	s.Handle(context.Background(), request(t, "register_account", 1, RegisterAccountReq{Network: "libera", Account: "wanted", Password: "hunter2"}))
	recv(t, s, "ok")
	conn.connGen.Add(1) // the IRC connection is replaced
	h.clearRegistration("libera", conn.ConnGeneration())
	got := decode[AccountRegistrationData](t, recv(t, s, "account_registration"))
	if got.Step != "register" || got.Result != "failed" || got.Code != "CONNECTION_LOST" || got.Account != "wanted" {
		t.Fatalf("notice to the owner = %+v", got)
	}
	// Nothing is said when nothing was pending, or for the current generation.
	h.clearRegistration("libera", conn.ConnGeneration())
	s.Handle(context.Background(), request(t, "verify_account", 2, VerifyAccountReq{Network: "libera", Code: "c0de"}))
	recv(t, s, "ok")
	h.clearRegistration("libera", conn.ConnGeneration())
	expectSilence(t, s)
}

// The notice for a request lost to a reconnect is ordered against other
// requests on the network: while one is between its claim and its
// acknowledgment (regMu held), the loss of an older one is not published —
// it could otherwise be read by the dialog as the failure of the NEW
// exchange, which shares its step.
func TestLostRegistrationNoticeIsOrdered(t *testing.T) {
	h, conn, s, _ := regHarness(t, map[string]bool{accountRegistrationCap: true}, "")
	s.Handle(context.Background(), request(t, "register_account", 1, RegisterAccountReq{Network: "libera", Password: "hunter2"}))
	recv(t, s, "ok")
	conn.connGen.Add(1)
	h.regMu.Lock() // another request is being claimed, sent and acknowledged
	done := make(chan struct{})
	go func() { h.clearRegistration("libera", conn.ConnGeneration()); close(done) }()
	select {
	case <-done:
		t.Fatal("the loss was handled while another request held the ordering lock")
	case <-time.After(50 * time.Millisecond):
	}
	expectSilence(t, s)
	h.regMu.Unlock()
	<-done
	if got := decode[AccountRegistrationData](t, recv(t, s, "account_registration")); got.Code != "CONNECTION_LOST" {
		t.Fatalf("notice = %+v", got)
	}
}

// Standard replies about METADATA answer the connection's own requests and
// are not shown: a sync of someone who has already left fails routinely.
func TestMetadataFailuresAreNotShown(t *testing.T) {
	_, _, s, feed := regHarness(t, map[string]bool{}, "")
	feed(":srv FAIL METADATA INVALID_TARGET churnpal :Invalid metadata target")
	feed(":srv WARN METADATA SOMETHING x :whatever")
	feed(":srv FAIL JOIN SOMETHING #x :shown")
	if got := decode[ServerInfoData](t, recv(t, s, "server_info")).Text; !strings.Contains(got, "JOIN") {
		t.Fatalf("server_info = %q: a METADATA reply was shown, or the JOIN failure was not", got)
	}
}
