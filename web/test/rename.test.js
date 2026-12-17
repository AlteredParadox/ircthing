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
import { movedKey } from "../src/irc.js";

// A rename moves per-buffer composer state (the draft, the selected reply)
// to the buffer's new key, so an unfinished message is not lost.
test("movedKey carries an entry to the renamed buffer's key", () => {
	const drafts = new Map([["net\n#old", "half a sentence"], ["net\n#other", "x"]]);
	const moved = movedKey(drafts, "net\n#old", "net\n#new");
	eq([...moved], [["net\n#other", "x"], ["net\n#new", "half a sentence"]]);
	is(drafts.has("net\n#old"), true, "the original map is not mutated");
	// Nothing under the old key, or no change of key: the same map back.
	is(movedKey(drafts, "net\n#none", "net\n#new"), drafts);
	is(movedKey(drafts, "net\n#old", "net\n#old"), drafts);
	// The destination already has a draft of its own: it is kept.
	const both = new Map([["a", "from old"], ["b", "already here"]]);
	eq([...movedKey(both, "a", "b")], [["b", "already here"]]);
});
