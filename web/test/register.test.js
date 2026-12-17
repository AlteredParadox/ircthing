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
import { heldCredentials, registrationProblem, registrationSendFailed, registrationStep, registrationTimeout, requestOutcome } from "../src/accountreg.js";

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
	const sending = { phase: "sending", note: "", error: "", pending: "register" };
	eq(registrationStep(sending, { step: "register", result: "success", message: "Registered" }), { phase: "done", note: "Registered", error: "", pending: "" });
	const verify = registrationStep(sending, { step: "register", result: "verification_required", message: "Check your mail" });
	eq(verify, { phase: "verify", note: "Check your mail", error: "", pending: "" });
	eq(registrationStep(sending, { step: "register", result: "failed", code: "ACCOUNT_EXISTS", message: "Taken" }),
		{ phase: "form", note: "", error: "Taken (ACCOUNT_EXISTS)", pending: "" });
	// A wrong code returns to the code prompt, keeping the server's hint.
	const verifying = { ...verify, phase: "verifying", pending: "verify" };
	eq(registrationStep(verifying, { step: "verify", result: "failed", code: "INVALID_CODE", message: "Wrong code" }),
		{ phase: "verify", note: "Check your mail", error: "Wrong code (INVALID_CODE)", pending: "" });
	eq(registrationStep(verifying, { step: "verify", result: "success", message: "" }), { phase: "done", note: "", error: "", pending: "" });
	// Answers nobody is waiting for change nothing; nor does an answer to
	// the other step.
	const idle = { phase: "form", note: "", error: "", pending: "" };
	is(registrationStep(idle, { step: "register", result: "success", message: "x" }), idle);
	is(registrationStep(verify, { step: "verify", result: "failed", code: "X", message: "x" }), verify);
	is(registrationStep(sending, { step: "verify", result: "success" }), sending);
	is(registrationStep(sending, { step: "register", result: "something-new" }), sending);
});

test("an answer that comes after the dialog stopped waiting still completes the exchange", () => {
	const timedOut = registrationTimeout({ phase: "sending", note: "", error: "", pending: "register" });
	is(timedOut.phase, "form");
	is(timedOut.pending, "register");
	is(/No answer/.test(timedOut.error), true);
	// The account WAS created and wants a code: the dialog must get there,
	// not offer the registration form for a second REGISTER.
	eq(registrationStep(timedOut, { step: "register", result: "verification_required", message: "Check your mail" }),
		{ phase: "verify", note: "Check your mail", error: "", pending: "" });
	eq(registrationStep(timedOut, { step: "register", result: "success", message: "ok" }),
		{ phase: "done", note: "ok", error: "", pending: "" });
	// A late failure is shown where the dialog is, and settles what was owed.
	const failed = registrationStep(timedOut, { step: "register", result: "failed", code: "X", message: "no" });
	is(failed.phase, "form");
	is(failed.pending, "");
	const v = registrationTimeout({ phase: "verifying", note: "Check your mail", error: "", pending: "verify" });
	is(v.phase, "verify");
	is(v.pending, "verify");
	is(v.note, "Check your mail");
	const idle = { phase: "verify", note: "x", error: "", pending: "" };
	is(registrationTimeout(idle), idle);
});

// Timeout, an edited retry refused as busy, then the ORIGINAL request's
// success: the dialog finishes with the credentials the server received.
test("a refused retry does not replace the credentials of the accepted request", () => {
	const first = { account: "me", password: "first-pw" };
	let held = heldCredentials({ account: "", password: "" }, first, "accepted");
	let state = registrationTimeout({ phase: "sending", note: "", error: "", pending: "register" });
	// The user edits the password and submits again; the hub answers busy.
	held = heldCredentials(held, { account: "me", password: "edited-pw" }, requestOutcome({ code: "busy" }));
	eq(held, first);
	// The first request's answer arrives and completes the exchange.
	state = registrationStep(state, { step: "register", result: "success", message: "ok" });
	is(state.phase, "done");
	is(held.password, "first-pw");
});

// The hub's acknowledgment never arrives (the browser's connection stalled)
// — but the command went out and the server accepted it. That is not a
// refusal: the exchange stays pending with its credentials, and the outcome
// still completes it. An explicit refusal does settle it.
test("an acknowledgment that times out keeps the exchange; a refusal ends it", () => {
	is(requestOutcome(undefined), "accepted");
	is(requestOutcome({ code: "unavailable", message: "no" }), "refused");
	is(requestOutcome(new Error("timeout")), "uncertain");

	const sending = { phase: "sending", note: "", error: "", pending: "register" };
	const attempt = { account: "me", password: "sent-pw" };
	// No acknowledgment.
	let state = registrationSendFailed(sending, new Error("timeout"));
	let held = heldCredentials({ account: "", password: "" }, attempt, requestOutcome(new Error("timeout")));
	is(state.phase, "form");
	is(state.pending, "register");
	is(/No acknowledgment/.test(state.error), true);
	eq(held, attempt);
	// The server did get it, and wants a code: the dialog gets there.
	state = registrationStep(state, { step: "register", result: "verification_required", message: "Check your mail" });
	eq(state, { phase: "verify", note: "Check your mail", error: "", pending: "" });
	// Same for a VERIFY whose acknowledgment is lost.
	const v = registrationSendFailed({ phase: "verifying", note: "Check your mail", error: "", pending: "verify" }, new Error("timeout"));
	is(v.phase, "verify");
	is(v.pending, "verify");
	is(registrationStep(v, { step: "verify", result: "success", message: "ok" }).phase, "done");

	// An explicit refusal: nothing is owed, and its credentials are not kept.
	const refused = registrationSendFailed(sending, { code: "unavailable", message: "needs TLS" });
	is(refused.pending, "");
	is(refused.error, "needs TLS");
	eq(heldCredentials({ account: "", password: "" }, attempt, "refused"), { account: "", password: "" });
	// "busy" leaves the EARLIER exchange owed.
	is(registrationSendFailed({ phase: "sending", note: "", error: "", pending: "register" }, { code: "busy", message: "wait" }).pending, "register");
	// An uncertain retry does not displace credentials already held.
	eq(heldCredentials(attempt, { account: "me", password: "retry-pw" }, "uncertain"), attempt);
});
