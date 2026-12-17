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
import { REGISTRATION_START, registeredText, registrationProblem, registrationSent, registrationStep, registrationTimeout, requestOutcome } from "../src/accountreg.js";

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

const first = { account: "me", password: "first-pw" };
const sending = { ...REGISTRATION_START, phase: "sending" };
const timeout = new Error("timeout"); // no code: the hub did not answer
const busy = { code: "busy", message: "still waiting" };

test("an acknowledged request is the exchange; its answers complete it", () => {
	is(requestOutcome(undefined), "accepted");
	is(requestOutcome(busy), "refused");
	is(requestOutcome(timeout), "uncertain");
	// Nothing is owned until the hub acknowledges: an answer before that is
	// somebody else's.
	is(registrationStep(sending, { step: "register", result: "success" }), sending);
	const owned = registrationSent(sending, "register", first, undefined);
	is(owned.pending, "register");
	eq(owned.cred, first);
	const done = registrationStep(owned, { step: "register", result: "success", message: "Registered" });
	is(done.phase, "done");
	eq(done.cred, first);
	// Verification: the credentials stay with the exchange through the code step.
	let v = registrationStep(owned, { step: "register", result: "verification_required", message: "Check your mail" });
	is(v.phase, "verify");
	is(v.note, "Check your mail");
	is(v.pending, "");
	v = registrationSent({ ...v, phase: "verifying" }, "verify", null, undefined);
	is(v.pending, "verify");
	eq(v.cred, first);
	// A wrong code returns to the code prompt and keeps the credentials.
	const wrong = registrationStep(v, { step: "verify", result: "failed", code: "INVALID_CODE", message: "Wrong code" });
	is(wrong.phase, "verify");
	is(wrong.error, "Wrong code (INVALID_CODE)");
	eq(wrong.cred, first);
	is(registrationStep(v, { step: "verify", result: "success" }).phase, "done");
	// An answer to the other step, or an unknown result, changes nothing.
	is(registrationStep(owned, { step: "verify", result: "success" }), owned);
	is(registrationStep(owned, { step: "register", result: "something-new" }), owned);
});

test("a late answer still completes the exchange after the dialog stopped waiting", () => {
	const owned = registrationSent(sending, "register", first, undefined);
	const timedOut = registrationTimeout(owned);
	is(timedOut.phase, "form");
	is(timedOut.pending, "register");
	is(/No answer/.test(timedOut.error), true);
	is(registrationStep(timedOut, { step: "register", result: "verification_required", message: "m" }).phase, "verify");
	const done = registrationStep(timedOut, { step: "register", result: "success", message: "ok" });
	is(done.phase, "done");
	eq(done.cred, first);
	const idle = { ...REGISTRATION_START, phase: "verify" };
	is(registrationTimeout(idle), idle);
});

// Timeout, an edited retry refused as busy, then the ORIGINAL request's
// success: the dialog finishes with the credentials the server received.
test("a retry refused as busy does not replace the owned exchange's credentials", () => {
	let st = registrationTimeout(registrationSent(sending, "register", first, undefined));
	st = registrationSent({ ...st, phase: "sending" }, "register", { account: "me", password: "edited-pw" }, busy);
	is(st.pending, "register");
	eq(st.cred, first);
	is(st.phase, "form");
	st = registrationStep(st, { step: "register", result: "success", message: "ok" });
	is(st.phase, "done");
	is(st.cred.password, "first-pw");
});

// A freshly opened dialog whose request is refused as busy owns nothing: the
// answer to the closed dialog's request is delivered to this session too,
// and must not be taken — there are no credentials here to install.
test("a fresh dialog refused as busy does not claim another exchange's answer", () => {
	const st = registrationSent(sending, "register", { account: "me", password: "new-dialog-pw" }, busy);
	is(st.pending, "");
	is(st.cred, null);
	is(st.error, "still waiting");
	is(registrationStep(st, { step: "register", result: "success", message: "ok" }), st);
});

// Failed REGISTER -> corrected retry -> its acknowledgment times out -> the
// server accepted it. The password installed is the corrected one: a failed
// attempt's credentials are retired with it.
test("a failed registration's credentials never supply a later one", () => {
	let st = registrationSent(sending, "register", { account: "me", password: "rejected-pw" }, undefined);
	st = registrationStep(st, { step: "register", result: "failed", code: "WEAK_PASSWORD", message: "too weak" });
	is(st.phase, "form");
	is(st.pending, "");
	is(st.cred, null);
	const corrected = { account: "me", password: "corrected-pw" };
	st = registrationSent({ ...st, phase: "sending" }, "register", corrected, timeout);
	is(st.pending, "register");
	eq(st.cred, corrected);
	is(/No acknowledgment/.test(st.error), true);
	st = registrationStep(st, { step: "register", result: "success", message: "ok" });
	is(st.phase, "done");
	is(st.cred.password, "corrected-pw");
});

// A lost acknowledgment for VERIFY keeps the exchange too; an explicit
// refusal of a request changes nothing about what is owned.
test("lost acknowledgments keep the exchange; refusals change nothing", () => {
	let v = { ...REGISTRATION_START, phase: "verifying", note: "Check your mail", cred: first };
	v = registrationSent(v, "verify", null, timeout);
	is(v.phase, "verify");
	is(v.pending, "verify");
	eq(v.cred, first);
	is(registrationStep(v, { step: "verify", result: "success", message: "ok" }).phase, "done");
	const refused = registrationSent(sending, "register", first, { code: "unavailable", message: "needs TLS" });
	is(refused.pending, "");
	is(refused.cred, null);
	is(refused.error, "needs TLS");
});

// The IRC connection is replaced while a registration is owed: the hub
// reports the exchange as failed, and the dialog retires it — password
// included — instead of holding it for an answer that cannot come.
test("a lost connection ends the exchange and retires its credentials", () => {
	let st = registrationTimeout(registrationSent(sending, "register", first, undefined));
	st = registrationStep(st, { step: "register", result: "failed", code: "CONNECTION_LOST", message: "replaced" });
	is(st.pending, "");
	is(st.cred, null);
	is(st.phase, "form");
	// A later registration installs its own password.
	const next = { account: "me", password: "second-pw" };
	st = registrationSent({ ...st, phase: "sending" }, "register", next, undefined);
	st = registrationStep(st, { step: "register", result: "success", message: "ok" });
	is(st.cred.password, "second-pw");
});

// Once registered, the server's own words and ours are separate paragraphs.
// Joined into one line they read as a single sentence whenever the server's
// has no full stop ("Account successfully registered You are signed in now.").
test("the server's note and ours are not run together", () => {
	const two = registeredText("Account successfully registered");
	is(two.length, 2);
	is(two[0], "Account successfully registered", "the server's words, untouched");
	is(two[1].startsWith("You are signed in now."), true);
	// Whatever its punctuation, it is shown as it came.
	is(registeredText("  Welcome aboard!  ")[0], "Welcome aboard!");
	is(registeredText("Done.")[0], "Done.");
	// The server said nothing: one paragraph, in our words.
	for (const none of ["", "   ", undefined, null]) {
		const one = registeredText(none);
		is(one.length, 1);
		is(one[0].startsWith("The account is registered. You are signed in now."), true);
	}
});
