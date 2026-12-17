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
import { parseInput } from "../src/irc.js";
import { canModerate } from "../src/memberlist.js";

test("/topic sets a topic literally; /cleartopic clears it", () => {
	eq(parseInput("/topic new words", "#go"), { type: "cmd", command: "TOPIC", params: ["#go", "new words"] });
	// Clearing is an EMPTY topic parameter ("TOPIC #go :") and its own command.
	eq(parseInput("/cleartopic", "#go"), { type: "cmd", command: "TOPIC", params: ["#go", ""] });
	is(parseInput("/cleartopic now", "#go").type, "error");
	is(parseInput("/cleartopic", "alice").type, "error"); // not a channel
	const bare = parseInput("/topic", "#go");
	is(bare.type, "error");
	is(bare.message.includes("/cleartopic"), true, bare.message);
});

// "Edit topic" prefills the composer with "/topic <current topic>". If
// another client set a topic that looks like a flag, submitting it unchanged
// must set that same text again — not clear the topic.
test("an existing topic that looks like a flag round-trips through Edit topic", () => {
	for (const topic of ["-delete", "-clear", "--", "-"]) {
		eq(parseInput(`/topic ${topic}`, "#go"), { type: "cmd", command: "TOPIC", params: ["#go", topic] }, topic);
	}
});

test("moderation of others' messages is offered from halfop up", () => {
	for (const p of ["~", "&", "@", "%"]) is(canModerate(p), true, p);
	for (const p of ["+", "", undefined, null]) is(canModerate(p), false, String(p));
});
