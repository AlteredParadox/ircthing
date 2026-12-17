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
import { movedComposer } from "../src/irc.js";

// A rename moves a buffer's composer state — the draft and the reply
// selected for it — to the buffer's new key, as one unit.
test("movedComposer carries draft and reply to the renamed buffer's key", () => {
	const drafts = new Map([["net\n#old", "half a sentence"], ["net\n#other", "x"]]);
	const replies = new Map([["net\n#old", { msgid: "m1" }]]);
	const [d, r] = movedComposer(drafts, replies, "net\n#old", "net\n#new");
	eq([...d], [["net\n#other", "x"], ["net\n#new", "half a sentence"]]);
	eq([...r], [["net\n#new", { msgid: "m1" }]]);
	is(drafts.has("net\n#old"), true, "the original maps are not mutated");
	// Nothing under the old key, or no change of key: the same maps back.
	const same = movedComposer(drafts, replies, "net\n#none", "net\n#new");
	is(same[0], drafts);
	is(same[1], replies);
	is(movedComposer(drafts, replies, "net\n#old", "net\n#old")[0], drafts);
});

// Both names already in use: the destination keeps ITS pair whole. A draft
// must never end up with the other buffer's reply target.
test("movedComposer never mixes one buffer's draft with the other's reply", () => {
	// The destination has a draft but no reply; the source has both.
	let [d, r] = movedComposer(
		new Map([["old", "source text"], ["new", "destination text"]]),
		new Map([["old", { msgid: "source-reply" }]]),
		"old", "new",
	);
	eq([...d], [["new", "destination text"]]);
	eq([...r], [], "the destination's draft did not pick up the source's reply target");
	// The inverse: the destination has a selected reply but no text yet.
	[d, r] = movedComposer(
		new Map([["old", "source text"]]),
		new Map([["old", { msgid: "source-reply" }], ["new", { msgid: "destination-reply" }]]),
		"old", "new",
	);
	eq([...d], [], "the source's text was not attached to the destination's reply");
	eq([...r], [["new", { msgid: "destination-reply" }]]);
});
