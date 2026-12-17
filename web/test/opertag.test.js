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
import { renderable } from "../src/irc.js";

const ev = (raw) => ({ raw, command: "PRIVMSG", sender: "lunchd", buffer: "#go" });

test("draft/oper marks an operator's message, with the operator name when given", () => {
	is(renderable(ev("@draft/oper=launchd :lunchd!u@h PRIVMSG #go :it's me!")).oper, "launchd");
	is(renderable(ev("@draft/oper :lunchd!u@h PRIVMSG #go :you can see I'm an oper")).oper, true);
	is(renderable(ev("@time=x;draft/oper;msgid=1 :lunchd!u@h PRIVMSG #go :hi")).oper, true);
	is(renderable(ev(":lunchd!u@h PRIVMSG #go :don't mind me")).oper, undefined);
	// Only the tag counts, and only the draft name (the spec forbids the
	// unprefixed one until it is final).
	is(renderable(ev(":lunchd!u@h PRIVMSG #go :draft/oper=x")).oper, undefined);
	is(renderable(ev("@oper=launchd :lunchd!u@h PRIVMSG #go :hi")).oper, undefined);
});
