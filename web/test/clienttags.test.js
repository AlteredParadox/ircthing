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
import { hasReply, renderable, tagValue } from "../src/irc.js";

const ev = (raw, buffer = "#go") => {
	const command = / (PRIVMSG|NOTICE) /.exec(raw)[1];
	return { raw, command, sender: "bob", buffer };
};

test("+reply: the parent msgid is read from the ratified and the draft tag", () => {
	is(renderable(ev("@msgid=2;+reply=abc :bob!u@h PRIVMSG #go :yes")).reply, "abc");
	is(renderable(ev("@+draft/reply=abc :bob!u@h PRIVMSG #go :yes")).reply, "abc");
	is(renderable(ev("@+reply=abc :bob!u@h PRIVMSG #go :\x01ACTION nods\x01")).reply, "abc");
	is(renderable(ev(":bob!u@h PRIVMSG #go :+reply=abc is just text")).reply, "");
	// The ratified name wins when both are present.
	is(renderable(ev("@+draft/reply=old;+reply=new :bob!u@h PRIVMSG #go :x")).reply, "new");
});

test("tag values are unescaped per message-tags", () => {
	is(tagValue({ "+reply": "a\\:b\\sc\\\\d\\r\\n" }, ["+reply"]), "a;b c\\d\r\n");
	is(tagValue({ "+reply": "plain" }, ["+reply"]), "plain");
	is(tagValue({ "+reply": "trailing\\" }, ["+reply"]), "trailing"); // lone backslash is dropped
	is(tagValue({}, ["+reply"]), "");
	is(tagValue({ "+reply": "" }, ["+reply", "+draft/reply"]), "");
});

test("hasReply looks only at the tag section of the raw line", () => {
	is(hasReply("@time=x;+reply=abc :n!u@h PRIVMSG #c :hi"), true);
	is(hasReply("@+draft/reply=abc :n!u@h PRIVMSG #c :hi"), true);
	is(hasReply("@time=x :n!u@h PRIVMSG #c :+reply=abc"), false);
	is(hasReply(":n!u@h PRIVMSG #c :+reply=abc"), false);
	is(hasReply(""), false);
});

test("+channel-context: the row is private when the hub says so", () => {
	// The hub decides (it knows the network's channel types and whether the
	// buffer was renamed since) and flags the event; the row follows it.
	const flagged = { ...ev("@+channel-context=#go :bot!b@h NOTICE me :help", "#go"), private: true };
	is(renderable(flagged).private, true);
	is(renderable({ ...ev("@+channel-context=+modeless :bot!b@h NOTICE me :help", "+modeless"), private: true }).private, true);
	// Without the flag the tag alone marks nothing: the hub did not honour
	// it (the row sits in the query), or it rode on a real channel message.
	is(renderable(ev("@+channel-context=#go :bot!b@h NOTICE me :help", "bot")).private, undefined);
	is(renderable(ev("@+channel-context=#go :bot!b@h PRIVMSG #go :hi", "#go")).private, undefined);
	eq(renderable(ev(":bot!b@h PRIVMSG #go :hi", "#go")), { kind: "msg", text: "hi", bot: false, reply: "" });
});
