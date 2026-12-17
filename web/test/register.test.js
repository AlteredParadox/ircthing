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
import { registrationProblem, registrationStep, registrationTimeout } from "../src/accountreg.js";

test("registrationProblem applies what the capability says", () => {
	const ok = { account: "me", email: "", password: "hunter2" };
	is(registrationProblem({}, ok), "");
	is(registrationProblem(null, ok), "");
	is(registrationProblem({}, { ...ok, password: "" }), "Choose a password.");
	// Limits are in bytes: "pässwörd" is 8 characters, 10 bytes.
	is(registrationProblem({ min_password: 10 }, { ...ok, password: "pässwörd" }), "");
	is(registrationProblem({ min_password: 11 }, { ...ok, password: "pässwörd" }), "The password must be at least 11 bytes long.");
	is(registrationProblem({ max_password: 9 }, { ...ok, password: "pässwörd" }), "The password can be at most 9 bytes long.");
	is(registrationProblem({}, { ...ok, password: "two\nlines" }), "The password cannot contain a line break.");
	is(registrationProblem({ email_required: true }, ok), "This network requires an email address.");
	is(registrationProblem({ email_required: true }, { ...ok, email: "a@example.org" }), "");
	is(registrationProblem({}, { ...ok, email: "a b@example.org" }), "The email address cannot contain spaces.");
	// The account name is ours to choose only with custom-account-name.
	is(registrationProblem({}, { ...ok, account: "two words" }), "");
	is(registrationProblem({ custom_name: true }, { ...ok, account: "two words" }), "The account name cannot be empty or contain spaces.");
});

test("registrationStep follows the server's answers", () => {
	const sending = { phase: "sending", note: "", error: "" };
	eq(registrationStep(sending, { result: "success", message: "Registered" }), { phase: "done", note: "Registered", error: "" });
	const verify = registrationStep(sending, { result: "verification_required", message: "Check your mail" });
	eq(verify, { phase: "verify", note: "Check your mail", error: "" });
	eq(registrationStep(sending, { result: "failed", code: "ACCOUNT_EXISTS", message: "Taken" }),
		{ phase: "form", note: "", error: "Taken (ACCOUNT_EXISTS)" });
	// A wrong code returns to the code prompt, keeping the server's hint.
	const verifying = { ...verify, phase: "verifying" };
	eq(registrationStep(verifying, { result: "failed", code: "INVALID_CODE", message: "Wrong code" }),
		{ phase: "verify", note: "Check your mail", error: "Wrong code (INVALID_CODE)" });
	eq(registrationStep(verifying, { result: "success", message: "" }), { phase: "done", note: "", error: "" });
	// Answers nobody is waiting for (another device registering) change nothing.
	const idle = { phase: "form", note: "", error: "" };
	is(registrationStep(idle, { result: "success", message: "x" }), idle);
	is(registrationStep(verify, { result: "failed", code: "X", message: "x" }), verify);
	is(registrationStep(sending, { result: "something-new" }), sending);
});

test("registrationTimeout returns to the step that was waiting", () => {
	const t = registrationTimeout({ phase: "sending", note: "", error: "" });
	is(t.phase, "form");
	is(/No answer/.test(t.error), true);
	const v = registrationTimeout({ phase: "verifying", note: "Check your mail", error: "" });
	is(v.phase, "verify");
	is(v.note, "Check your mail");
	const idle = { phase: "verify", note: "x", error: "" };
	is(registrationTimeout(idle), idle);
});
