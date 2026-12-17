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

test("/topic sets, /topic -delete clears, a bare /topic explains both", () => {
	eq(parseInput("/topic new words", "#go"), { type: "cmd", command: "TOPIC", params: ["#go", "new words"] });
	// Clearing is an EMPTY topic parameter ("TOPIC #go :").
	eq(parseInput("/topic -delete", "#go"), { type: "cmd", command: "TOPIC", params: ["#go", ""] });
	// Only the exact flag clears; anything else is topic text.
	eq(parseInput("/topic -delete this later", "#go"), { type: "cmd", command: "TOPIC", params: ["#go", "-delete this later"] });
	const bare = parseInput("/topic", "#go");
	is(bare.type, "error");
	is(bare.message.includes("-delete"), true, bare.message);
	is(parseInput("/topic -delete", "alice").type, "error"); // not a channel
});
