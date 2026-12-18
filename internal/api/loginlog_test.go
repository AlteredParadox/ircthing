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

package api

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
)

// captureLog redirects the standard logger to a buffer for the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})
	return &buf
}

// TestLoginLoggingForFail2ban verifies the log lines a fail2ban filter
// keys on: a failed credential attempt and a backoff-rejected retry both
// carry the source IP; the attempted username is escaped and can't inject
// a log line; and a successful login is audited distinctly. Each case
// uses a fresh server so per-source backoff from a prior failure doesn't
// bleed in (httptest connects from 127.0.0.1, the logged source).

func TestLoginLoggingFailure(t *testing.T) {
	ts, _ := newTestServer(t)
	buf := captureLog(t)
	login(t, ts, "AlteredParadox", "wrong-password")
	if got := buf.String(); !strings.Contains(got, "login: failed authentication from 127.0.0.1") {
		t.Fatalf("failed-login log missing/wrong: %q", got)
	}
}

func TestLoginLoggingUsernameCannotInject(t *testing.T) {
	ts, _ := newTestServer(t)
	buf := captureLog(t)
	// A JSON-escaped newline is valid in transit and decodes to a REAL
	// newline server-side — the actual log-injection vector. Post a
	// marshaled body (the login helper does raw concat, which a real
	// newline would make invalid JSON). %q in the log must escape it so
	// the line does not break in two.
	body, _ := json.Marshal(map[string]string{"username": "eve\ninjected 9.9.9.9", "password": "x"})
	req, _ := http.NewRequest("POST", ts.URL+"/api/login", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", ts.URL)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	line := strings.TrimRight(buf.String(), "\n")
	if strings.Contains(line, "\n") {
		t.Fatalf("username injected a newline into the log: %q", line)
	}
	if !strings.Contains(line, "login: failed authentication from 127.0.0.1") {
		t.Fatalf("failed-login log missing: %q", line)
	}
}

func TestLoginLoggingRateLimited(t *testing.T) {
	ts, _ := newTestServer(t)
	buf := captureLog(t)
	// The first failure installs per-source backoff; the next request is
	// rejected before the credential check and logged distinctly, so a
	// fail2ban filter still sees the continued abuse.
	login(t, ts, "AlteredParadox", "wrong")
	buf.Reset()
	login(t, ts, "AlteredParadox", "wrong-again")
	if got := buf.String(); !strings.Contains(got, "login: rate-limited from 127.0.0.1") {
		t.Fatalf("rate-limited log missing/wrong: %q", got)
	}
	// Amplification guard: further blocked requests in the SAME backoff
	// window must NOT each emit a line — one failure must not let an
	// attacker flood the journal.
	buf.Reset()
	for i := 0; i < 5; i++ {
		login(t, ts, "AlteredParadox", "still-wrong")
	}
	if got := buf.String(); strings.Contains(got, "rate-limited") {
		t.Fatalf("rate-limited log not deduped within a window: %q", got)
	}
}

func TestLoginLoggingSuccess(t *testing.T) {
	ts, _ := newTestServer(t)
	buf := captureLog(t)
	resp := login(t, ts, "AlteredParadox", "hunter2")
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("login = %d", resp.StatusCode)
	}
	if got := buf.String(); !strings.Contains(got, "login: authenticated from 127.0.0.1") {
		t.Fatalf("success audit log missing: %q", got)
	}
}

func TestLoginLoggingPasswordChanged(t *testing.T) {
	ts, _ := newTestServer(t)
	// Authenticate, then rotate the password; the successful rotation must
	// be audited (it revokes every other session).
	cookie := sessionCookieOf(t, login(t, ts, "AlteredParadox", "hunter2"))
	buf := captureLog(t)
	req, _ := http.NewRequest("POST", ts.URL+"/api/password",
		strings.NewReader(`{"current":"hunter2","new":"new-passphrase-123"}`))
	req.AddCookie(cookie)
	req.Header.Set("Origin", ts.URL)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("change password = %d, want 204", resp.StatusCode)
	}
	if got := buf.String(); !strings.Contains(got, "login: password changed from 127.0.0.1") {
		t.Fatalf("password-change audit log missing: %q", got)
	}
}

// fail2banRegexes reads the shipped filter and returns its failregex lines
// as Go regular expressions, with <HOST> as a capture group.
func fail2banRegexes(t *testing.T) []*regexp.Regexp {
	t.Helper()
	conf, err := os.ReadFile("../../deploy/fail2ban/ircthing.conf")
	if err != nil {
		t.Fatal(err)
	}
	var prefix string
	var out []*regexp.Regexp
	inFail := false
	for _, line := range strings.Split(string(conf), "\n") {
		switch {
		case strings.HasPrefix(line, "_prefix = "):
			prefix = strings.TrimPrefix(line, "_prefix = ")
			continue
		case strings.HasPrefix(line, "failregex = "):
			inFail, line = true, strings.TrimPrefix(line, "failregex = ")
		case inFail && strings.HasPrefix(line, " "):
			line = strings.TrimSpace(line)
		default:
			inFail = false
			continue
		}
		line = strings.ReplaceAll(line, "%(_prefix)s", prefix)
		out = append(out, regexp.MustCompile(strings.ReplaceAll(line, "<HOST>", `(\S+)`)))
	}
	if prefix == "" || len(out) != 3 {
		t.Fatalf("read prefix %q and %d failregex lines from the filter, want 3", prefix, len(out))
	}
	return out
}

// The shipped fail2ban filter matches the lines we log, in the form fail2ban
// sees them. With backend = systemd that is not the bare message: fail2ban
// puts "<hostname> <identifier>[<pid>]: " in front of it (filtersystemd.py,
// formatJournalEntry; checked against fail2ban 1.1.0).
func TestFail2banFilterMatchesJournalLines(t *testing.T) {
	res := fail2banRegexes(t)
	source := func(line string) string {
		for _, re := range res {
			if m := re.FindStringSubmatch(line); m != nil {
				return m[1]
			}
		}
		return ""
	}
	ts, _ := newTestServer(t)
	buf := captureLog(t)
	login(t, ts, "AlteredParadox", "wrong-password")
	failed := strings.TrimRight(buf.String(), "\n")
	buf.Reset()
	login(t, ts, "AlteredParadox", "wrong-again")
	limited := strings.TrimRight(buf.String(), "\n")
	if !strings.HasPrefix(failed, "login: failed authentication from ") || !strings.HasPrefix(limited, "login: rate-limited from ") {
		t.Fatalf("logged %q then %q", failed, limited)
	}
	for _, prefix := range []string{"", "host1 ircd-web[1234]: ", "host1 3f2a9c1d7e5b[811]: "} {
		for _, line := range []string{failed, limited, "login: failed password-change verification from 127.0.0.1"} {
			if got := source(prefix + line); got != "127.0.0.1" {
				t.Errorf("%q: banned source %q, want 127.0.0.1", prefix+line, got)
			}
		}
	}
	for _, line := range []string{
		`host1 ircd-web[1234]: login: authenticated from 127.0.0.1 (user "AlteredParadox")`,
		// Text that only looks like one of our lines further in.
		`host1 ircd-web[1234]: irc["x"] login: rate-limited from 198.51.100.3`,
		`host1 word login: rate-limited from 198.51.100.4`,
		`host1 ircd-web[1234]: network "x": loading client certificate: "open /a\nlogin: rate-limited from 198.51.100.5"`,
	} {
		if got := source(line); got != "" {
			t.Errorf("%q: matched, banning %q", line, got)
		}
	}
	// A name made to look like a second line does not move the capture.
	if got := source(`host1 ircd-web[1234]: login: failed authentication from 203.0.113.12 (user "a\") login: failed authentication from 198.51.100.1 (")`); got != "203.0.113.12" {
		t.Errorf("crafted user name: banned source %q, want 203.0.113.12", got)
	}
}
