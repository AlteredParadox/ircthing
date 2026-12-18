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

// The dialog's state is { phase, note, error, pending, cred }.
//
// phase is what is shown: "form" (fill in and send), "sending", "verify"
// (the server wants a code), "verifying", "done".
//
// pending and cred describe the EXCHANGE this dialog owns, if any: the step
// whose answer the server still owes ("register" | "verify" | ""), and the
// credentials that went out with its REGISTER. They are set together and
// only when the hub has acknowledged the request (or may have — see
// registrationSent), and they are what decides whether a server answer is
// ours and which password a success installs. What is typed in the fields
// plays no part after that.
export const REGISTRATION_START = { phase: "form", note: "", error: "", pending: "", cred: null };

// requestOutcome classifies how a request to the hub ended:
//
//	"accepted"  — the hub acknowledged it: the command went to the server.
//	"refused"   — the hub answered with an error (busy, not available, not
//	              sent): the command did NOT go to the server.
//	"uncertain" — no answer from the hub in time (the browser's connection
//	              stalled or dropped). The command may well have gone out.
export function requestOutcome(error) {
	if (!error) return "accepted";
	return error.code ? "refused" : "uncertain";
}

// registrationSent folds the hub's reaction to a request into the state.
// step is "register" or "verify"; attempt the credentials a REGISTER went
// out with; error the rejection, or undefined for an acknowledgment.
//
//   - Accepted: this dialog now owns the exchange — its step is pending,
//     and for a REGISTER its credentials are the attempt's.
//   - Refused: nothing went to the server, so nothing changes hands. An
//     exchange this dialog already owns stays owned (a retry answered
//     "busy" while the first request is still open); a dialog that owns
//     none — freshly opened while another's request is open — still owns
//     none, and will not take that request's answer for its own.
//   - Uncertain: the command may have gone out. If the dialog owns no
//     exchange it takes this one, so the server's outcome can complete it;
//     one it already owns is left alone.
export function registrationSent(state, step, attempt, error) {
	const outcome = requestOutcome(error);
	const waiting = state.phase === "sending" || state.phase === "verifying";
	let back = state.phase;
	if (waiting) back = state.phase === "verifying" ? "verify" : "form";
	const own = (st) => ({ ...st, pending: step, cred: step === "register" ? attempt : st.cred });
	if (outcome === "accepted") return own(state);
	if (outcome === "refused") {
		return { ...state, phase: back, error: error.message || "The request could not be sent." };
	}
	const lost = "No acknowledgment of the request. It may still have gone out — if the server answers, this dialog will pick it up.";
	return { ...(state.pending ? state : own(state)), phase: back, error: lost };
}

// registrationStep folds one "account_registration" push into the state.
// A push counts only for the exchange this dialog owns: the step that is
// pending. It does not matter what the dialog is showing — it may have
// stopped waiting (registrationTimeout) — and a dialog that owns nothing
// ignores every push.
//
// A failed REGISTER ends the exchange and retires its credentials: they
// were refused, and must never be what a LATER registration installs. A
// failed VERIFY keeps them — the account exists and still needs its code.
export function registrationStep(state, ev) {
	if (!state.pending || (ev.step && ev.step !== state.pending)) return state;
	const said = ev.message || "";
	if (ev.result === "success") return { ...state, phase: "done", note: said, error: "", pending: "" };
	if (ev.result === "verification_required") return { ...state, phase: "verify", note: said, error: "", pending: "" };
	if (ev.result === "failed") {
		const waiting = state.phase === "sending" || state.phase === "verifying";
		const registering = state.pending === "register";
		let phase = state.phase;
		if (waiting) phase = registering ? "form" : "verify";
		return {
			...state,
			phase,
			error: (said || "The server refused the request.") + (ev.code ? ` (${ev.code})` : ""),
			pending: "",
			cred: registering ? null : state.cred,
		};
	}
	return state;
}

// REGISTRATION_WAIT_MS is how long the dialog waits for the server's answer.
// (The hub keeps the network's one registration slot until the answer
// arrives or the network reconnects; a retry before that is refused as
// busy, with a message saying so.)
export const REGISTRATION_WAIT_MS = 45000;

// registrationTimeout is what the dialog falls back to when no answer came:
// the step it was on, with an explanation. The exchange stays owned, so a
// late answer still completes it. Not waiting: unchanged.
export function registrationTimeout(state) {
	if (state.phase !== "sending" && state.phase !== "verifying") return state;
	return {
		...state,
		phase: state.phase === "verifying" ? "verify" : "form",
		error: "No answer from the server yet. If it still comes, this dialog will pick it up; a new attempt is refused until it does or the network reconnects.",
	};
}

// registeredText is what the dialog says once the account exists, as
// separate paragraphs: the server's own words, when it said anything, and
// then ours. The two are never run together into one line — the server's
// sentence may or may not end in a full stop ("Account successfully
// registered"), and its punctuation is not ours to guess or to add.
export function registeredText(note) {
	const ours =
		"You are signed in now. The account name and password have been put into this network's SASL fields — save the network to keep signing in with them.";
	const said = String(note || "").trim();
	return said ? [said, ours] : ["The account is registered. " + ours];
}
