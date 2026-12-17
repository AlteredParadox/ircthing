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

import { useEffect, useRef, useState } from "preact/hooks";
import { heldCredentials, REGISTRATION_WAIT_MS, registrationProblem, registrationStep, registrationTimeout } from "./accountreg.js";

// RegisterDialog registers a services account on a connected network with
// draft/account-registration (REGISTER, then VERIFY if the server asks for a
// code) and hands the result to onRegistered({ account, password }) — the
// network form puts it in its SASL fields.
//
// event is the latest "account_registration" push (any network); request
// sends a websocket request and returns a promise.
export function RegisterDialog({ network, nick, info, event, request, onRegistered, onClose }) {
	const [account, setAccount] = useState(nick || "");
	const [email, setEmail] = useState("");
	const [password, setPassword] = useState("");
	const [code, setCode] = useState("");
	const [state, setState] = useState({ phase: "form", note: "", error: "", pending: "" });
	// What was actually SENT. A late answer completes that exchange — with
	// those credentials, not with whatever has been typed into the fields
	// since.
	const submitted = useRef({ account: "", password: "" });
	// The account the server answered for, once it has (it may fold case).
	const [registered, setRegistered] = useState("");
	useEffect(() => {
		const onKey = (e) => e.key === "Escape" && onClose();
		globalThis.addEventListener("keydown", onKey);
		return () => globalThis.removeEventListener("keydown", onKey);
	}, []);

	useEffect(() => {
		if (!event || event.network !== network) return;
		setState((st) => {
			const next = registrationStep(st, event);
			if (next !== st && event.account) setRegistered(event.account);
			return next;
		});
	}, [event]);

	const { phase, note, error } = state;
	// An answer that never comes — the browser's connection dropped after
	// the request was accepted, or the server said nothing — must not leave
	// the dialog on "Registering…" for good. What was typed is kept.
	useEffect(() => {
		if (phase !== "sending" && phase !== "verifying") return undefined;
		const t = setTimeout(() => setState((st) => registrationTimeout(st)), REGISTRATION_WAIT_MS);
		return () => clearTimeout(t);
	}, [phase]);
	const name = info?.custom_name ? account.trim() : nick || "";
	useEffect(() => {
		if (phase === "done") onRegistered({ account: registered || submitted.current.account || name, password: submitted.current.password });
	}, [phase]);

	const problem = registrationProblem(info, { account, email, password });
	// The request was not accepted (busy, not sent): nothing is owed for it —
	// unless an earlier exchange is still pending, which this must not erase.
	const fail = (e) => setState((st) => {
		const waiting = st.phase === "sending" || st.phase === "verifying";
		const busy = e?.code === "busy";
		return {
			...st,
			phase: waiting ? (st.phase === "verifying" ? "verify" : "form") : st.phase,
			error: e?.message || "The request could not be sent.",
			pending: busy ? st.pending : "",
		};
	});

	function submit(e) {
		e.preventDefault();
		if (phase === "form") {
			if (problem) return setState((st) => ({ ...st, error: problem }));
			// The credentials are recorded only once the hub has ACCEPTED the
			// request. A retry after a timeout is refused as busy while the
			// first request is still owed its answer — and that answer must
			// then install the password the server actually received, not
			// the one typed into the refused retry.
			const attempt = { account: name, password };
			setState((st) => ({ phase: "sending", note: "", error: "", pending: st.pending || "register" }));
			request("register_account", {
				network,
				account: info?.custom_name && name !== nick ? name : "",
				email: email.trim(),
				password,
			}).then(() => {
				submitted.current = heldCredentials(submitted.current, attempt, true);
			}, fail);
		} else if (phase === "verify" && code.trim()) {
			setState((st) => ({ ...st, phase: "verifying", error: "", pending: "verify" }));
			request("verify_account", { network, account: registered || submitted.current.account || name, code: code.trim() }).catch(fail);
		}
	}

	const waiting = phase === "sending" || phase === "verifying";
	return (
		<div class="search-scrim" aria-hidden="true">
			<form class="settings-panel chan-prompt" onSubmit={submit}>
				<div class="settings-head">
					<div class="settings-title">Register an account on {network}</div>
					<button type="button" class="search-close" onClick={onClose} title="Close (Esc)">✕</button>
				</div>
				<div class="settings-body">
					{phase === "done" ? (
						<>
							<div class="settings-note">
								{note || "The account is registered."} You are signed in now. The account
								name and password have been put into this network's SASL fields —
								save the network to keep signing in with them.
							</div>
							<div class="nf-actions">
								<div class="nf-spacer" />
								<button type="button" class="btn-accent" onClick={onClose} autofocus>Done</button>
							</div>
						</>
					) : phase === "verify" || phase === "verifying" ? (
						<>
							<div class="settings-note">{note || "The server needs a verification code to finish."}</div>
							<label class="nf-field">
								<span class="nf-label">Verification code</span>
								<input class="rule-input" autocomplete="one-time-code" value={code} onInput={(e) => setCode(e.currentTarget.value)} disabled={waiting} autofocus />
							</label>
							{error && <div class="cmd-error">{error}</div>}
							<div class="nf-actions">
								<div class="nf-spacer" />
								<button type="submit" class="btn-accent" disabled={waiting || !code.trim()}>{waiting ? "Verifying…" : "Verify"}</button>
							</div>
						</>
					) : (
						<>
							<div class="settings-note">
								Creates an account with this network's services, for the nick you are
								connected with. The password is sent to the network over this
								connection and is not stored until you save the network.
							</div>
							<label class="nf-field">
								<span class="nf-label">Account</span>
								<input class="rule-input" autocomplete="off" value={info?.custom_name ? account : nick || ""} onInput={(e) => setAccount(e.currentTarget.value)} disabled={waiting || !info?.custom_name} />
							</label>
							<label class="nf-field">
								<span class="nf-label">{info?.email_required ? "Email" : "Email (optional)"}</span>
								<input class="rule-input" type="email" autocomplete="email" value={email} onInput={(e) => setEmail(e.currentTarget.value)} disabled={waiting} />
							</label>
							<label class="nf-field">
								<span class="nf-label">Password</span>
								<input class="rule-input" type="password" autocomplete="new-password" value={password} onInput={(e) => setPassword(e.currentTarget.value)} disabled={waiting} />
							</label>
							{error && <div class="cmd-error">{error}</div>}
							<div class="nf-actions">
								<div class="nf-spacer" />
								<button type="submit" class="btn-accent" disabled={waiting}>{waiting ? "Registering…" : "Register"}</button>
							</div>
						</>
					)}
				</div>
			</form>
		</div>
	);
}
