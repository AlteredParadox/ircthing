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

// The logic of the "Register account" dialog (register.jsx), kept free of
// markup so it can be tested: draft/account-registration,
// https://ircv3.net/specs/extensions/account-registration.

// registrationProblem says why a registration form cannot be sent yet, or
// "" when it can. info is the network's draft/account-registration offer
// ({ custom_name, email_required, min_password, max_password }); password
// limits are in BYTES, as the capability states them.
export function registrationProblem(info, { account, email, password }) {
	const bytes = new TextEncoder().encode(password).length;
	if (!password) return "Choose a password.";
	if (info?.min_password && bytes < info.min_password) return `The password must be at least ${info.min_password} bytes long.`;
	if (info?.max_password && bytes > info.max_password) return `The password can be at most ${info.max_password} bytes long.`;
	if (/[\r\n]/.test(password)) return "The password cannot contain a line break.";
	if (info?.email_required && !email.trim()) return "This network requires an email address.";
	if (/\s/.test(email.trim())) return "The email address cannot contain spaces.";
	if (info?.custom_name && (!account.trim() || /\s/.test(account.trim()))) return "The account name cannot be empty or contain spaces.";
	return "";
}

// registrationStep folds one "account_registration" push into the dialog's
// state: { phase, note, error, pending }. Phases: "form" (fill in and send),
// "sending", "verify" (the server wants a code), "verifying", "done".
//
// pending names the exchange whose answer is still owed ("register" |
// "verify" | ""), separately from the phase: the dialog stops WAITING after
// a while (registrationTimeout), but the answer can still come — the hub
// keeps the request's slot until it does — and must then complete the
// exchange it belongs to. So a push counts while its step is pending,
// whatever the phase shows.
export function registrationStep(state, ev) {
	const waiting = state.phase === "sending" || state.phase === "verifying";
	const owed = state.pending || (state.phase === "sending" ? "register" : state.phase === "verifying" ? "verify" : "");
	if (!owed || (ev.step && ev.step !== owed)) return state;
	const said = ev.message || "";
	if (ev.result === "success") return { phase: "done", note: said, error: "", pending: "" };
	if (ev.result === "verification_required") return { phase: "verify", note: said, error: "", pending: "" };
	if (ev.result === "failed") {
		const error = (said || "The server refused the request.") + (ev.code ? ` (${ev.code})` : "");
		const back = owed === "verify" ? "verify" : "form";
		return { phase: waiting ? back : state.phase, note: state.note, error, pending: "" };
	}
	return state;
}

// REGISTRATION_WAIT_MS is how long the dialog waits for the server's answer.
// (The hub keeps the network's one registration slot until the answer
// arrives or the network reconnects; a retry before that is refused as
// busy, with a message saying so.)
export const REGISTRATION_WAIT_MS = 45000;

// registrationTimeout is what the dialog falls back to when no answer came:
// the step it was on, with an explanation. Not waiting: unchanged.
export function registrationTimeout(state) {
	if (state.phase !== "sending" && state.phase !== "verifying") return state;
	const verifying = state.phase === "verifying";
	return {
		phase: verifying ? "verify" : "form",
		note: state.note,
		error: "No answer from the server yet. If it still comes, this dialog will pick it up; a new attempt is refused until it does or the network reconnects.",
		// Still owed: see registrationStep.
		pending: verifying ? "verify" : "register",
	};
}

// A request to the hub ends one of three ways, and they are not alike:
//
//	"accepted"  — the hub acknowledged it: the command went to the server.
//	"refused"   — the hub answered with an error (busy, not available, not
//	              sent): the command did NOT go to the server.
//	"uncertain" — no answer from the hub in time (the browser's connection
//	              stalled or dropped). The command may well have gone out,
//	              and the server may have accepted it.
export function requestOutcome(error) {
	if (!error) return "accepted";
	return error.code ? "refused" : "uncertain";
}

// heldCredentials is the rule for which credentials a finished registration
// installs: those of the request that reached the server. An accepted
// request's replace what was held; a refused one's replace nothing; an
// uncertain one's are kept only if nothing is held yet — an earlier request
// that is still owed its answer keeps its own.
export function heldCredentials(held, attempt, outcome) {
	if (outcome === "accepted") return attempt;
	if (outcome === "uncertain" && !held.password) return attempt;
	return held;
}

// registrationSendFailed folds a request that was not acknowledged into the
// dialog's state. An explicit refusal settles it — nothing is owed (unless
// it was "busy": then an EARLIER exchange is, and stays so). No answer at
// all settles nothing: the exchange stays pending, so that the server's
// outcome, if it comes, still completes it.
export function registrationSendFailed(state, error) {
	const waiting = state.phase === "sending" || state.phase === "verifying";
	const outcome = requestOutcome(error);
	const owed = state.pending || (state.phase === "verifying" ? "verify" : state.phase === "sending" ? "register" : "");
	return {
		...state,
		phase: waiting ? (state.phase === "verifying" ? "verify" : "form") : state.phase,
		error: outcome === "refused"
			? error.message || "The request could not be sent."
			: "No acknowledgment of the request. It may still have gone out — if the server answers, this dialog will pick it up.",
		pending: outcome === "refused" && error.code !== "busy" ? "" : owed,
	};
}
