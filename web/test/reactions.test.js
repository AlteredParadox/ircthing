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
import { applyReactionPush } from "../src/irc.js";

const list = () => [
	{ id: 1, msgid: "m1", raw: "a" },
	{ id: 2, raw: "no msgid" },
	{ id: 3, msgid: "m3", raw: "c", reactions: [{ reaction: "👍", nicks: ["alice"] }] },
];

test("a reaction push adds, joins and removes reactions on the named message", () => {
	let l = list();
	const first = l;
	l = applyReactionPush(l, { msgid: "m1", nick: "bob", reaction: "🎉" });
	eq(l[0].reactions, [{ reaction: "🎉", nicks: ["bob"] }]);
	is(first[0].reactions, undefined, "the original event object is not mutated");
	is(l[2], first[2], "other rows keep their identity");

	l = applyReactionPush(l, { msgid: "m3", nick: "bob", reaction: "👍" });
	eq(l[2].reactions, [{ reaction: "👍", nicks: ["alice", "bob"] }]);
	l = applyReactionPush(l, { msgid: "m3", nick: "bob", reaction: "lol" });
	eq(l[2].reactions.map((r) => r.reaction), ["👍", "lol"]);

	l = applyReactionPush(l, { msgid: "m3", nick: "alice", reaction: "👍", removed: true });
	eq(l[2].reactions[0], { reaction: "👍", nicks: ["bob"] });
	l = applyReactionPush(l, { msgid: "m3", nick: "bob", reaction: "👍", removed: true });
	eq(l[2].reactions, [{ reaction: "lol", nicks: ["bob"] }], "an emptied reaction disappears");
});

test("a push that changes nothing returns the same list", () => {
	const l = list();
	is(applyReactionPush(l, { msgid: "absent", nick: "bob", reaction: "👍" }), l, "message not loaded");
	is(applyReactionPush(l, { msgid: "m3", nick: "alice", reaction: "👍" }), l, "already reacted");
	is(applyReactionPush(l, { msgid: "m3", nick: "bob", reaction: "👍", removed: true }), l, "never reacted");
	is(applyReactionPush(l, { msgid: "m1", nick: "bob", reaction: "👍", removed: true }), l, "no reactions at all");
	is(applyReactionPush(l, { msgid: undefined, nick: "bob", reaction: "👍" }), l, "no msgid never matches a msgid-less row");
});
