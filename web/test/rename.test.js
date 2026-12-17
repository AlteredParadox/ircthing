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

import { deepStrictEqual as eq, strictEqual as is } from "node:assert";
import { test } from "node:test";
import { parseInput, renderable } from "../src/irc.js";

test("/rename renames the current channel, with an optional reason", () => {
	eq(parseInput("/rename #boring", "#boaring"), { type: "cmd", command: "RENAME", params: ["#boaring", "#boring"] });
	eq(
		parseInput("/rename #boring Typo fix", "#boaring"),
		{ type: "cmd", command: "RENAME", params: ["#boaring", "#boring", "Typo fix"] },
	);
	is(parseInput("/rename", "#boaring").type, "error");
	is(parseInput("/rename notachannel", "#boaring").type, "error");
	is(parseInput("/rename #boring", "alice").type, "error"); // not in a channel
	// CHANTYPES decide what a channel name is.
	eq(parseInput("/rename !ops", "!staff", "!"), { type: "cmd", command: "RENAME", params: ["!staff", "!ops"] });
});

test("a RENAME line says who renamed the channel, from what to what", () => {
	const ev = (raw) => ({ raw, command: "RENAME", sender: "op", buffer: "#boring" });
	eq(renderable(ev(":op!u@h RENAME #boaring #boring :Typo fix")), {
		kind: "system", mark: "•", markClass: "mode",
		text: "op renamed the channel from #boaring to #boring (Typo fix)",
	});
	// The server always sends the reason parameter, possibly empty.
	is(renderable(ev(":op!u@h RENAME #coding #programming :")).text, "op renamed the channel from #coding to #programming");
});
