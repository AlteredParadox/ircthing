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
import { applyReactionLog, applyReactionPush, rememberReaction } from "../src/irc.js";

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

// A history page is a snapshot. A reaction published after the snapshot but
// before the page was queued reaches the client first — and is then
// overwritten by the page's stale rows unless the log is replayed over it.
test("the reaction log puts back changes a stale history page would undo", () => {
	const log = new Map();
	rememberReaction(log, "net\n#go", { msgid: "m1", nick: "bob", reaction: "🎉" });
	rememberReaction(log, "net\n#go", { msgid: "m3", nick: "alice", reaction: "👍", removed: true });
	// The page was cut before either push: no 🎉 on m1, alice's 👍 still on m3.
	const page = applyReactionLog(list(), log.get("net\n#go"));
	eq(page[0].reactions, [{ reaction: "🎉", nicks: ["bob"] }]);
	eq(page[2].reactions, []);
	// Replaying over a page that already reflects them changes nothing.
	is(applyReactionLog(page, log.get("net\n#go")), page);
	// The last entry for a key is its state: add then withdraw leaves none.
	rememberReaction(log, "net\n#go", { msgid: "m1", nick: "bob", reaction: "🎉", removed: true });
	eq(applyReactionLog(list(), log.get("net\n#go"))[0].reactions, []);
	// No log for the buffer: the list is returned as it is.
	const l = list();
	is(applyReactionLog(l, log.get("net\n#other")), l);
});

test("the reaction log is bounded per buffer and across buffers", () => {
	const log = new Map();
	for (let i = 0; i < 200; i++) rememberReaction(log, "net\n#go", { msgid: "m" + i, nick: "bob", reaction: "x" });
	is(log.get("net\n#go").length, 64);
	is(log.get("net\n#go").at(-1).msgid, "m199", "the newest entries are the ones kept");
	for (let i = 0; i < 200; i++) rememberReaction(log, "net\nbuf" + i, { msgid: "m", nick: "bob", reaction: "x" });
	is(log.size, 64);
	rememberReaction(log, "net\n#x", { nick: "bob", reaction: "x" }); // no msgid: ignored
	is(log.has("net\n#x"), false);
});

// Reactions that arrive in replayed history are stored without a push, so
// after a history_changed the log may be missing a withdrawal. The app drops
// the buffer's log then; with it gone the refetched page stands as it is,
// instead of having the logged "add" put back over it.
test("a dropped reaction log leaves the refetched page alone", () => {
	const log = new Map();
	rememberReaction(log, "net\n#go", { msgid: "m1", nick: "bob", reaction: "🎉" });
	// Kept, the log would resurrect bob's 🎉 on a page that no longer has it.
	eq(applyReactionLog(list(), log.get("net\n#go"))[0].reactions, [{ reaction: "🎉", nicks: ["bob"] }]);
	log.delete("net\n#go"); // what the history_changed handler does
	const page = list();
	is(applyReactionLog(page, log.get("net\n#go")), page);
});
