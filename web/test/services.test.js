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

import { strictEqual as is } from "node:assert";
import { test } from "node:test";
import { sensitiveInput, servicesTarget } from "../src/irc.js";

test("servicesTarget recognises services bots, not channels or ordinary nicks", () => {
	for (const t of ["NickServ", "chanserv", "AuthServ", "NickServ@services.libera.chat", "Q@CServe.quakenet.org", "x@channels.undernet.org"]) {
		is(servicesTarget(t), true, t);
	}
	for (const t of ["Q", "x", "alice", "#nickserv", "observ", "Conserv", "preserv@host", "", undefined, "q@"]) {
		is(servicesTarget(t), false, String(t));
	}
});

test("what is said to services is not kept for Up/Down recall", () => {
	is(sensitiveInput("/msg NickServ IDENTIFY hunter2", "*"), true);
	is(sensitiveInput("/MSG nickserv identify hunter2", "#go"), true);
	is(sensitiveInput("/query ChanServ IDENTIFY #go secret", "#go"), true);
	is(sensitiveInput("/notice Q@CServe.quakenet.org AUTH me pw", "#go"), true);
	// Plain text typed in a services query.
	is(sensitiveInput("IDENTIFY hunter2", "NickServ"), true);
	// So is anything else that is sent to that query: an escaped slash, /me.
	is(sensitiveInput("//identify hunter2", "NickServ"), true);
	is(sensitiveInput("/me whispers hunter2", "NickServ"), true);
	is(sensitiveInput("/me waves", "#go"), false);
	// Everything else is recalled as before.
	is(sensitiveInput("/msg alice hello", "*"), false);
	is(sensitiveInput("hello", "#go"), false);
	is(sensitiveInput("/nick other", "NickServ"), false);
	is(sensitiveInput("/join #nickserv", "*"), false);
	is(sensitiveInput("", "NickServ"), false);
});
