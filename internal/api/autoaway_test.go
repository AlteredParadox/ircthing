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
	"net/http"
	"strings"
	"testing"
)

// The auto-away switch (draft/pre-away) is on by default, editable via PUT
// /api/config as a group of its own, and reported back by GET.
func TestAutoAwayToggleRuntime(t *testing.T) {
	ts, srv := newTestServerWithRef(t)
	cookie := sessionCookieOf(t, login(t, ts, "AlteredParadox", "hunter2"))
	do := func(method, body string) *http.Response {
		req, _ := http.NewRequest(method, ts.URL+"/api/config", strings.NewReader(body))
		req.AddCookie(cookie)
		req.Header.Set("Origin", ts.URL) // same-origin
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	get := func() bool {
		t.Helper()
		var cfg struct {
			AutoAway bool `json:"auto_away"`
		}
		resp := do("GET", "")
		decodeJSON(t, resp, &cfg)
		resp.Body.Close()
		return cfg.AutoAway
	}
	if !get() {
		t.Fatal("auto-away should default on")
	}
	resp := do("PUT", `{"auto_away":false}`)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("disable PUT = %d", resp.StatusCode)
	}
	resp.Body.Close()
	if get() || srv.hub.AutoAway() {
		t.Fatal("auto-away still on after the PUT")
	}
	// It is a group of its own: not combinable with another in one patch.
	resp = do("PUT", `{"auto_away":true,"previews":false}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("mixed patch = %d, want 400", resp.StatusCode)
	}
	resp.Body.Close()
	if get() {
		t.Fatal("a rejected mixed patch changed the setting")
	}
	resp = do("PUT", `{"auto_away":true}`)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("enable PUT = %d", resp.StatusCode)
	}
	resp.Body.Close()
	if !get() {
		t.Fatal("auto-away not back on")
	}
}
