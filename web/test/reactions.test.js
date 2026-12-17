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
import { applyReactionLog, applyReactionPush, captureReactions, foldFor, reactedBy, reactionBytes, releaseReactions, rememberReaction, trimNewest } from "../src/irc.js";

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
// overwritten by the page's stale rows unless what was captured during the
// request is replayed over it.
test("pushes captured during a history request are put back over its page", () => {
	const store = new Map();
	const cap = captureReactions(store, "net\n#go");
	rememberReaction(store, "net\n#go", { msgid: "m1", nick: "bob", reaction: "🎉" });
	rememberReaction(store, "net\n#go", { msgid: "m3", nick: "alice", reaction: "👍", removed: true });
	rememberReaction(store, "net\n#other", { msgid: "m1", nick: "eve", reaction: "x" }); // no request there
	releaseReactions(store, "net\n#go", cap);
	is(store.size, 0, "nothing is kept once the request has settled");
	// The page was cut before either push: no 🎉 on m1, alice's 👍 still on m3.
	const page = applyReactionLog(list(), cap);
	eq(page[0].reactions, [{ reaction: "🎉", nicks: ["bob"] }]);
	eq(page[2].reactions, []);
	// Replaying over a page that already reflects them changes nothing.
	is(applyReactionLog(page, cap), page);
});

// Only pushes from the request's own lifetime are replayed. An older "add"
// must not be put back over a fresh page: the withdrawal that followed may
// have come through IRC history replay, which is stored without a push.
test("a push from before the request is not replayed over its page", () => {
	const store = new Map();
	rememberReaction(store, "net\n#go", { msgid: "m1", nick: "bob", reaction: "🎉" }); // live, no request open
	// ...bob's withdrawal is recovered by replay (no push); the browser refetches:
	const cap = captureReactions(store, "net\n#go");
	releaseReactions(store, "net\n#go", cap);
	const fresh = list(); // the authoritative page: no 🎉 on m1
	is(applyReactionLog(fresh, cap), fresh);
	is(applyReactionLog(fresh, undefined), fresh);
});

test("overlapping requests each capture; a capture is bounded", () => {
	const store = new Map();
	const a = captureReactions(store, "net\n#go");
	rememberReaction(store, "net\n#go", { msgid: "m1", nick: "bob", reaction: "1" });
	const b = captureReactions(store, "net\n#go");
	rememberReaction(store, "net\n#go", { msgid: "m1", nick: "bob", reaction: "2" });
	releaseReactions(store, "net\n#go", a);
	rememberReaction(store, "net\n#go", { msgid: "m1", nick: "bob", reaction: "3" });
	releaseReactions(store, "net\n#go", b);
	eq(a.map((d) => d.reaction), ["1", "2"]);
	eq(b.map((d) => d.reaction), ["2", "3"]);
	is(store.size, 0);
	const c = captureReactions(store, "k");
	for (let i = 0; i < 1000; i++) rememberReaction(store, "k", { msgid: "m" + i, nick: "bob", reaction: "x" });
	rememberReaction(store, "k", { nick: "bob", reaction: "x" }); // no msgid: ignored
	is(c.length, 256);
	// A capture that overflowed is marked and never replayed: it may hold an
	// addition whose later withdrawal it missed.
	is(c.overflow, true);
	const page = [{ id: 1, msgid: "m0", raw: "a" }];
	is(applyReactionLog(page, c), page);
	const small = captureReactions(store, "k2");
	rememberReaction(store, "k2", { msgid: "m0", nick: "bob", reaction: "x" });
	is(small.overflow, undefined);
});

test("reactions count towards a row's retained size", () => {
	is(reactionBytes({ raw: "x" }), 0);
	const ev = { reactions: [{ reaction: "👍", nicks: ["alice", "bob"] }, { reaction: "🎉", nicks: ["carol"] }] };
	is(reactionBytes(ev), ("👍".length + 16) + (5 + 8) + (3 + 8) + ("🎉".length + 16) + (5 + 8));
});

// Identity is the nick under IRC casemapping. After a case-only nick change
// a withdrawal removes the original, a repeat does not count twice, and the
// chip's toggle knows the reaction is ours.
test("a case-only nick change is the same person for reactions", () => {
	const l = [{ id: 1, msgid: "m1", raw: "a", reactions: [{ reaction: "👍", nicks: ["Alice", "bob"] }] }];
	const again = applyReactionPush(l, { msgid: "m1", nick: "alice", reaction: "👍" });
	eq(again[0].reactions, [{ reaction: "👍", nicks: ["alice", "bob"] }], "one person, shown as now spelled");
	is(applyReactionPush(again, { msgid: "m1", nick: "alice", reaction: "👍" }), again);
	const gone = applyReactionPush(l, { msgid: "m1", nick: "ALICE", reaction: "👍", removed: true });
	eq(gone[0].reactions, [{ reaction: "👍", nicks: ["bob"] }]);
	// rfc1459 casemapping: [ ] \ ~ fold to { } | ^.
	const odd = [{ id: 1, msgid: "m1", raw: "a", reactions: [{ reaction: "x", nicks: ["nick[away]"] }] }];
	eq(applyReactionPush(odd, { msgid: "m1", nick: "NICK{AWAY}", reaction: "x", removed: true })[0].reactions, []);
	is(reactedBy(["Alice", "bob"], "alice"), true);
	is(reactedBy(["Alice", "bob"], "carol"), false);
	is(reactedBy(["Alice"], ""), false);
	is(reactedBy(undefined, "alice"), false);
});

// The comparison is the NETWORK's. On an ascii network "Nick[" and "Nick{"
// are two people: both can react, and each withdraws only their own. On an
// rfc1459 network they are one.
test("reaction senders are compared with the network's casemapping", () => {
	const ascii = foldFor("ascii");
	const l = [{ id: 1, msgid: "m1", raw: "a" }];
	let a = applyReactionPush(l, { msgid: "m1", nick: "Nick[", reaction: "👍", fold: ascii });
	a = applyReactionPush(a, { msgid: "m1", nick: "Nick{", reaction: "👍", fold: ascii });
	eq(a[0].reactions, [{ reaction: "👍", nicks: ["Nick[", "Nick{"] }]);
	is(reactedBy(a[0].reactions[0].nicks, "nick[", ascii), true);
	a = applyReactionPush(a, { msgid: "m1", nick: "NICK{", reaction: "👍", removed: true, fold: ascii });
	eq(a[0].reactions, [{ reaction: "👍", nicks: ["Nick["] }], "only Nick{ withdrew");
	is(reactedBy(a[0].reactions[0].nicks, "Nick{", ascii), false);
	// The same two spellings on an rfc1459 network are one person.
	const rfc = foldFor("rfc1459");
	let b = applyReactionPush(l, { msgid: "m1", nick: "Nick[", reaction: "👍", fold: rfc });
	b = applyReactionPush(b, { msgid: "m1", nick: "Nick{", reaction: "👍", fold: rfc });
	eq(b[0].reactions, [{ reaction: "👍", nicks: ["Nick{"] }]);
	// rfc1459-strict folds the brackets but not ~ and ^.
	const strict = foldFor("rfc1459-strict");
	is(strict("A[~"), "a{~");
	is(foldFor("")("A[~"), "a{^");
	is(foldFor("unknown")("A[~"), "a{^");
	// Letters fold as IRC folds them: A–Z only.
	is(foldFor("ascii")("ÉCOLE"), "École", "É is not folded: only A–Z are");
	is(foldFor("rfc1459")("K\u212A"), "k\u212A", "the Kelvin sign is not a k");
	// A capture replays with the fold its pushes arrived under.
	const store = new Map();
	const cap = captureReactions(store, "k");
	rememberReaction(store, "k", { msgid: "m1", nick: "Nick[", reaction: "x", fold: ascii });
	rememberReaction(store, "k", { msgid: "m1", nick: "Nick{", reaction: "x", fold: ascii });
	eq(applyReactionLog(l, cap)[0].reactions, [{ reaction: "x", nicks: ["Nick[", "Nick{"] }]);
});

// A window paged back into history keeps its byte budget when reactions
// grow it — by giving up rows at the NEW end, never the ones being read.
test("trimNewest keeps the historical end within the budget", () => {
	const size = (e) => e.raw.length + reactionBytes(e);
	const rows = ["old-1", "old-2", "mid", "new-1", "new-2"].map((id) => ({ id, raw: "x".repeat(100) }));
	const total = rows.reduce((t, e) => t + size(e), 0);
	is(trimNewest(rows, total, 1000, size).list, rows, "within budget: untouched");
	// A reaction push enlarges an old row past the budget.
	const grown = applyReactionPush(rows.map((e) => ({ ...e, msgid: e.id })), { msgid: "old-1", nick: "a".repeat(120), reaction: "👍" });
	const bytes = grown.reduce((t, e) => t + size(e), 0);
	const w = trimNewest(grown, bytes, 450, size);
	eq(w.list.map((e) => e.id), ["old-1", "old-2", "mid"], "the newest rows went, the ones being read stayed");
	is(w.bytes <= 450, true);
	is(w.bytes, w.list.reduce((t, e) => t + size(e), 0));
	// The first row is kept even if it alone is over the budget.
	is(trimNewest(grown, bytes, 10, size).list.length, 1);
});
