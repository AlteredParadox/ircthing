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

import { useEffect, useState } from "preact/hooks";
import { ACCENT_RGB, ACCENTS, CLOCKS, MAX_NICK_SEP, MAX_PREFS_BYTES, prefsByteLength } from "./prefs.js";
import { uuid } from "./irc.js";
import { currentSubscription, invalidatePushAuth, isIOSNeedingInstall, pushSupported, subscribePush, unsubscribeForLogout, unsubscribePush } from "./push.js";

// NotifControl renders the notification section for the current
// permission state: unsupported, not yet granted, or toggleable.
function NotifControl({ perm, enabled, onEnable, onToggle }) {
	if (perm === "unsupported") {
		return <div class="settings-note">Not supported in this browser.</div>;
	}
	if (perm === "granted") {
		return (
			<label class="settings-toggle">
				<input
					type="checkbox"
					checked={enabled}
					onChange={(e) => onToggle(e.currentTarget.checked)}
				/>
				<span>While the app is open</span>
			</label>
		);
	}
	return (
		<button type="button" class="btn-accent" onClick={onEnable}>
			Enable notifications
		</button>
	);
}

// PushControl renders the Web Push state for THIS device: unsupported
// (with add-to-home-screen guidance on iOS, where the Push API only
// exists inside an installed web app), permission-blocked, or a toggle
// backed by the browser's real subscription state. pushKey is the VAPID
// applicationServerKey from /api/config (null while loading, "" when the
// server has none).
function PushControl({ pushKey }) {
	// "loading" | "off" | "on" | "busy" | "broken"
	const [state, setState] = useState("loading");
	const [err, setErr] = useState("");
	useEffect(() => {
		if (!pushSupported()) return undefined;
		let alive = true;
		// Race a timeout: currentSubscription awaits serviceWorker.ready,
		// which never settles if registration failed — this section must
		// not show "Checking…" forever.
		const timeout = new Promise((resolve) => setTimeout(() => resolve("timeout"), 3000));
		Promise.race([currentSubscription(), timeout])
			.then((sub) => {
				if (!alive) return;
				if (sub === "timeout") {
					setState("broken");
					return;
				}
				setState(sub ? "on" : "off");
			})
			.catch(() => alive && setState("off"));
		return () => {
			alive = false;
		};
	}, []);

	if (!pushSupported()) {
		return (
			<div class="settings-note">
				{isIOSNeedingInstall()
					? "Add ircthing to your Home Screen first (Share → Add to Home Screen), then enable push from the installed app."
					: "Not supported in this browser."}
			</div>
		);
	}
	if (globalThis.Notification?.permission === "denied" && state !== "on") {
		return (
			<div class="settings-note">
				Notifications are blocked for this site — allow them in your browser
				settings, then reopen this panel.
			</div>
		);
	}
	if (pushKey === "") {
		return <div class="settings-note">The server has not enabled push yet.</div>;
	}
	if (state === "broken") {
		return (
			<div class="settings-note">
				The service worker did not start — reload the app and try again.
			</div>
		);
	}
	if (state === "loading" || pushKey == null) {
		return <div class="settings-note">Checking…</div>;
	}

	const toggle = async () => {
		const was = state;
		setState("busy");
		setErr("");
		try {
			if (was === "on") {
				await unsubscribePush();
				setState("off");
			} else {
				// subscribePush returns null if the session boundary was
				// crossed mid-flow (epoch invalidated) — it did NOT
				// register, so don't claim "on".
				const sub = await subscribePush(pushKey);
				setState(sub ? "on" : "off");
			}
		} catch (e) {
			setState(was);
			setErr(
				e?.code === "denied"
					? "Permission was denied — allow notifications for this site to use push."
					: "Could not update push notifications. Check the connection and try again.",
			);
		}
	};
	return (
		<>
			<label class="settings-toggle">
				<input
					type="checkbox"
					checked={state === "on"}
					disabled={state === "busy"}
					onChange={toggle}
				/>
				<span>When away — push</span>
			</label>
			{err && <div class="cmd-error">{err}</div>}
		</>
	);
}

// Seg: a small segmented control — one button per option.
function Seg({ value, options, labels, onPick }) {
	return (
		<div class="seg">
			{options.map((o, i) => (
				<button
					type="button"
					key={o}
					class={o === value ? "on" : ""}
					onClick={() => onPick(o)}
				>{labels ? labels[i] : o}</button>
			))}
		</div>
	);
}

// ChangePassword posts to /api/password: verify current, set new (8–72 bytes,
// confirmed). The server rotates the stored login hash and revokes EVERY
// session (including this one), returning a deletion cookie — so a successful
// change signs the user out and onRotated routes back to login.
function ChangePassword({ onRotated }) {
	const [current, setCurrent] = useState("");
	const [next, setNext] = useState("");
	const [confirm, setConfirm] = useState("");
	const [msg, setMsg] = useState(null); // { ok, text } | null
	// Single-flight: without this, a double submit sends two requests — the
	// first rotates the password, the serialized second then fails against
	// the NEW hash and its later response overwrites the success message
	// with "current password is incorrect".
	const [busy, setBusy] = useState(false);

	async function submit(e) {
		e.preventDefault();
		if (busy) return;
		setMsg(null);
		// bcrypt (and the server) bound the password in BYTES, not JS code units.
		const bytes = new TextEncoder().encode(next).length;
		if (bytes < 8 || bytes > 72) {
			setMsg({ ok: false, text: "New password must be 8–72 bytes." });
			return;
		}
		if (next !== confirm) {
			setMsg({ ok: false, text: "New passwords do not match." });
			return;
		}
		setBusy(true);
		try {
			const r = await fetch("/api/password", {
				method: "POST",
				headers: { "Content-Type": "application/json" },
				body: JSON.stringify({ current, new: next }),
			});
			if (r.ok) {
				// The server revoked EVERY session (including this one) and set a
				// deletion cookie — there is no replacement token. Tell the user
				// and route back to login rather than leaving the modal open over
				// a now-dead session.
				setMsg({ ok: true, text: "Password changed — sign in again." });
				setCurrent("");
				setNext("");
				setConfirm("");
				onRotated?.();
			} else {
				setMsg({ ok: false, text: (await r.text()).trim() || "Change failed." });
			}
		} catch {
			setMsg({ ok: false, text: "Change failed." });
		} finally {
			setBusy(false);
		}
	}

	return (
		<form class="settings-section" onSubmit={submit}>
			<div class="settings-label">Change password</div>
			<div class="pref-row">
				<span class="pref-name">Current</span>
				<input class="pref-input" type="password" autocomplete="current-password" value={current} onInput={(e) => setCurrent(e.currentTarget.value)} />
			</div>
			<div class="pref-row">
				<span class="pref-name">New</span>
				<input class="pref-input" type="password" autocomplete="new-password" value={next} onInput={(e) => setNext(e.currentTarget.value)} />
			</div>
			<div class="pref-row">
				<span class="pref-name">Confirm</span>
				<input class="pref-input" type="password" autocomplete="new-password" value={confirm} onInput={(e) => setConfirm(e.currentTarget.value)} />
			</div>
			{msg && <div class={msg.ok ? "settings-note" : "cmd-error"}>{msg.text}</div>}
			<button class="btn-accent" type="submit" disabled={busy || !current || !next}>{busy ? "Changing…" : "Change password"}</button>
		</form>
	);
}

// fetchConfig GETs the server settings snapshot; null on any failure
// (callers keep their current values).
async function fetchConfig() {
	try {
		const r = await fetch("/api/config");
		return r.ok ? await r.json() : null;
	} catch {
		return null;
	}
}

// saveConfig PUTs a settings patch and reports whether the server accepted
// it (2xx). Callers revert their optimistic UI on false so this session
// can't silently diverge from the persisted state (and other devices).
async function saveConfig(patch) {
	try {
		const r = await fetch("/api/config", {
			method: "PUT",
			headers: { "Content-Type": "application/json" },
			body: JSON.stringify(patch),
		});
		return r.ok;
	} catch {
		return false;
	}
}

// Mutation-ordering state for the server-side settings, at MODULE level
// deliberately: these used to be per-modal-instance refs, so closing and
// reopening Settings created an independent save queue while the old
// instance's requests were still in flight — a delayed older "previews on"
// PUT could land after a newer "previews off" PUT and its stale callback
// could still flip onPreviews, silently reversing the user's privacy choice.
// One page-wide queue and one generation counter per setting serialize and
// version every save regardless of how many times the modal remounts.
// saveQueue: the next PUT is not sent until the previous settles, so an older
// request can never land after (and overwrite) a newer one server-side.
// *Gen: a callback only applies its result if it is still the LATEST save of
// that setting. Retention tracks its two dimensions (days, max) SEPARATELY:
// with a shared counter, a later max save suppressed the rollback of an
// earlier failed days save, leaving the UI showing a policy the server never
// accepted. *Saved: the last value the server CONFIRMED — failed saves roll
// the display back to it, never to an unpersisted in-memory edit.
const saveQueue = { current: Promise.resolve() };
const retentionGens = { days: { current: 0 }, max: { current: 0 } };
const sessionGen = { current: 0 };
const previewsGen = { current: 0 };
const awayGen = { current: 0 };
const retentionSaved = { current: null };
const sessionSaved = { current: null };
const previewsSaved = { current: null };
const awaySaved = { current: null };

// authEpoch scopes all queued settings work to one login session. Being
// module-global, the queue survives logout — without the epoch, a mutation
// queued before signing out would execute against the NEXT session's cookie,
// and a delayed previews callback could re-pin stale UI state after the
// login-phase reset. Work enqueued under an old epoch becomes a no-op.
const authEpoch = { current: 0 };

// enqueue serializes work on the save queue, dropping it (and anything it
// would have applied) if a logout/login boundary was crossed since it was
// queued. work receives a stale() probe and MUST recheck it after every
// await: the pre-call check alone can't stop a request already in flight
// when the epoch bumps, and its post-await callbacks would apply results
// (or re-pin preview state) into the NEXT session's UI.
function enqueue(work) {
	const epoch = authEpoch.current;
	const stale = () => epoch !== authEpoch.current;
	saveQueue.current = saveQueue.current.then(() => {
		if (stale()) return undefined; // crossed a logout: drop
		return work(stale);
	});
}

// resetSettingsSession invalidates every queued settings mutation and pending
// callback, and clears the confirmed-value baselines. Called by the app shell
// when the authenticated phase ends (logout, session expiry). Replacing the
// queue head DETACHES the new session from the old chain: a hung old request
// can no longer block the next session's saves (its own continuations still
// no-op via the epoch).
export function resetSettingsSession() {
	authEpoch.current++;
	saveQueue.current = Promise.resolve();
	retentionSaved.current = null;
	sessionSaved.current = null;
	previewsSaved.current = null;
	awaySaved.current = null;
}

// NickColorsRow surfaces the per-nick color overrides, which are otherwise
// only reachable from a nick's context menu — without it, a color set on
// someone you never see again is invisible state that still counts against
// the prefs byte budget. Individual colors are still cleared from that menu
// ("Use default"); this is just the count and the bulk escape hatch, with
// the same click-to-confirm as the network form's Remove.
function NickColorsRow({ prefs, onPrefs }) {
	const [confirm, setConfirm] = useState(false);
	const n = Object.keys(prefs.nickColors || {}).length;
	return (
		<div class="pref-row">
			<span class="pref-name">Nick colors</span>
			<div class="nc-manage">
				<span class="pref-hint">
					{n ? `${n} custom` : "none — right-click a nick to set one"}
				</span>
				{n > 0 && (
					<button
						type="button"
						class={"nf-danger" + (confirm ? " confirm" : "")}
						onClick={() => {
							if (!confirm) return setConfirm(true);
							setConfirm(false);
							onPrefs({ ...prefs, nickColors: {} });
						}}
					>
						{confirm ? "Really reset all?" : "Reset all"}
					</button>
				)}
			</div>
		</div>
	);
}

// Settings modal: appearance preferences, desktop-notification
// permission, and per-network highlight rules. Everything is edited live
// and persisted by the parent.
export function Settings({ networks, rules, onRules, prefs, prefsError, onPrefs, notifier, onPreviews, onClose, onLogout }) {
	const [perm, setPerm] = useState(notifier.permission());
	const [enabled, setEnabled] = useState(notifier.enabled);
	const [logoutErr, setLogoutErr] = useState(false);
	const netNames = Object.keys(networks).sort((a, b) => a.localeCompare(b));

	// Server-side settings, loaded on open and applied on change. The save
	// queue, generation guards, and confirmed-value baselines live at module
	// level (see above) so they survive the modal closing and reopening.
	const [previewsOn, setPreviewsOn] = useState(null); // null while loading
	const [autoAway, setAutoAway] = useState(null); // server-side switch, null while loading
	const [retention, setRetention] = useState(null); // { days, max } | null
	const [sessionDays, setSessionDays] = useState(null); // login cookie lifetime
	const [pushKey, setPushKey] = useState(null); // VAPID key; null loading, "" none
	const [about, setAbout] = useState(null); // { version, rss } from /api/config

	useEffect(() => {
		const onKey = (e) => e.key === "Escape" && onClose();
		globalThis.addEventListener("keydown", onKey);
		return () => globalThis.removeEventListener("keydown", onKey);
	}, []);

	useEffect(() => {
		// Load THROUGH the save queue, not alongside it: an unversioned GET racing
		// an in-flight save (e.g. the modal reopened while a previous instance's
		// PUT is still settling) would return the pre-save value and overwrite the
		// confirmed baselines with a stale snapshot — a later edit would then
		// silently undo the newer value. Enqueuing the fetch serializes it after
		// every pending save; the per-field generation guards additionally skip
		// applying any field the user re-edited while the GET itself was running.
		let alive = true;
		enqueue(async (stale) => {
			// Generations captured BEFORE the fetch: a field the user
			// re-edits while the GET runs keeps the newer local value.
			const gens = {
				days: retentionGens.days.current,
				max: retentionGens.max.current,
				session: sessionGen.current,
				previews: previewsGen.current,
				away: awayGen.current,
			};
			const d = await fetchConfig();
			if (!d || stale()) return; // logged out while the GET ran: drop it
			applyServerConfig(d, gens, () => alive);
		});
		return () => {
			alive = false;
		};
	}, []);

	// applyServerConfig adopts one /api/config snapshot under the per-
	// field generation guards captured before its fetch.
	function applyServerConfig(d, gens, alive) {
		// Not `|0`: that wraps values above 2^31-1 negative, corrupting
		// the display and making every later retention save a 400.
		const num = (v) => Math.max(0, Math.floor(Number(v) || 0));
		if (previewsGen.current === gens.previews) {
			previewsSaved.current = !!d.previews; // seed the confirmed baseline
			if (alive()) setPreviewsOn(!!d.previews);
		}
		if (awayGen.current === gens.away) {
			awaySaved.current = !!d.auto_away;
			if (alive()) setAutoAway(!!d.auto_away);
		}
		if (retentionGens.days.current === gens.days && retentionGens.max.current === gens.max) {
			const ret = { days: num(d.retention_days), max: num(d.retention_max_messages) };
			retentionSaved.current = ret;
			if (alive()) setRetention(ret);
		}
		if (sessionGen.current === gens.session) {
			const sess = num(d.session_ttl_days);
			sessionSaved.current = sess;
			if (alive()) setSessionDays(sess);
		}
		if (!alive()) return;
		// Read-only fields (no save path): no generation guards needed.
		setPushKey(typeof d.push_public_key === "string" ? d.push_public_key : "");
		setAbout({
			version: typeof d.version === "string" ? d.version : "",
			rss: typeof d.memory_rss_bytes === "number" ? d.memory_rss_bytes : 0,
		});
	}

	// Saves are serialized through the module-level saveQueue and versioned by
	// the module-level generation guards — see the block above saveConfig.
	function saveRetention(patch) {
		const dim = "days" in patch ? "days" : "max";
		const next = { ...retention, ...patch };
		setRetention(next);
		const gen = ++retentionGens[dim].current;
		// Send ONLY the edited dimension. The API is a partial patch (pointer
		// fields, read-modify-write under a server-side lock), so including the
		// untouched field from this client's possibly-stale snapshot would
		// overwrite a newer value another device (or a racing save) just wrote —
		// premature deletion or indefinite retention, silently.
		const body = dim === "days" ? { retention_days: patch.days } : { retention_max_messages: patch.max };
		enqueue(async (stale) => {
			const ok = await saveConfig(body);
			if (stale()) return; // logged out while the PUT ran: don't touch UI or baselines
			// Confirm only what this PUT actually carried: merge the patch into
			// the baseline rather than adopting the whole local snapshot.
			if (ok) retentionSaved.current = { ...(retentionSaved.current || next), ...patch };
			else if (gen === retentionGens[dim].current && retentionSaved.current) {
				// Roll back ONLY the failed dimension: the generations are
				// per-dimension, so a later (successful) save of the OTHER
				// dimension can't suppress this rollback and leave the UI
				// showing a policy the server never accepted.
				setRetention((cur) => ({ ...cur, [dim]: retentionSaved.current[dim] }));
			}
		});
	}
	function saveSessionDays(days) {
		setSessionDays(days);
		const gen = ++sessionGen.current;
		enqueue(async (stale) => {
			const ok = await saveConfig({ session_ttl_days: days });
			if (stale()) return;
			if (ok) sessionSaved.current = days;
			else if (gen === sessionGen.current && sessionSaved.current != null) setSessionDays(sessionSaved.current);
		});
	}
	// Clamp to a finite safe integer: enough digits make parseInt return
	// Infinity, which JSON serializes as null — the server's pointer-based
	// patch reads null as "field absent" (now a 400), while the old path
	// 204'd and the frontend recorded Infinity as a confirmed save. The
	// server-side caps (36500 days / 1e9 messages) then bound the value.
	const retNum = (v) => {
		const n = Number.parseInt(v, 10);
		if (!Number.isFinite(n) || n <= 0) return 0;
		return Math.min(n, Number.MAX_SAFE_INTEGER);
	};

	function togglePreviews(on) {
		// Only reflect the new state once the server confirms the write — a
		// failed save leaves the toggle where it was, so this session and other
		// devices do not diverge. Serialized through saveQueue with a generation
		// guard (same as saveRetention): two rapid toggles would otherwise race
		// their PUTs, and the response completing LAST — not the one carrying the
		// user's final choice — would set the visible state.
		const gen = ++previewsGen.current;
		enqueue(async (stale) => {
			const ok = await saveConfig({ previews: on });
			if (stale()) return; // logged out mid-flight: a late callback must not re-pin previews
			if (ok) {
				previewsSaved.current = on; // record every server-confirmed value
				if (gen === previewsGen.current) {
					setPreviewsOn(on);
					onPreviews?.(on);
				}
			} else if (gen === previewsGen.current && previewsSaved.current != null) {
				// Latest save failed: reconcile the UI to the last value the
				// server actually holds (an earlier queued save may have
				// succeeded), not to the failed toggle's target.
				setPreviewsOn(previewsSaved.current);
				onPreviews?.(previewsSaved.current);
			}
		});
	}

	// toggleAutoAway saves the server-side "away while no browser is
	// attached" switch; same confirm-then-show discipline as togglePreviews.
	function toggleAutoAway(on) {
		const gen = ++awayGen.current;
		enqueue(async (stale) => {
			const ok = await saveConfig({ auto_away: on });
			if (stale()) return;
			if (ok) {
				awaySaved.current = on;
				if (gen === awayGen.current) setAutoAway(on);
			} else if (gen === awayGen.current && awaySaved.current != null) {
				setAutoAway(awaySaved.current);
			}
		});
	}

	// Sign out deliberately invalidates the CURRENT session server-side
	// (a password change revokes every session, this one included). Only
	// leave the app once the server confirms the revocation; a network
	// failure must not show the login screen over a still-valid session.
	async function logout() {
		setLogoutErr(false);
		// Invalidate the push auth epoch FIRST: any resync or subscribe
		// still in flight bails at its next await instead of registering
		// against the session being torn down.
		invalidatePushAuth();
		// Retire THIS device's push subscription first, while the session
		// cookie still works: signing out must stop the notification tray
		// from receiving sender names and message text — a signed-out
		// shared machine kept getting PMs otherwise. unsubscribeForLogout
		// uses getRegistration (prompt), so it can neither hang the logout
		// nor resolve late and clobber the next login's subscription;
		// still bounded as belt-and-braces.
		const endpoint = await Promise.race([
			unsubscribeForLogout(),
			new Promise((resolve) => setTimeout(() => resolve(""), 3000)),
		]).catch(() => "");
		try {
			// Send the endpoint so the server deletes the subscription
			// authoritatively (the browser-side removal above is best-effort).
			const r = await fetch("/api/logout", {
				method: "POST",
				headers: { "Content-Type": "application/json" },
				body: JSON.stringify({ push_endpoint: endpoint || "" }),
			});
			if (!r.ok) throw new Error("logout failed: HTTP " + r.status);
			onLogout?.();
		} catch {
			setLogoutErr(true);
		}
	}

	async function enableNotif() {
		await notifier.requestAndEnable();
		setPerm(notifier.permission());
		setEnabled(notifier.enabled);
	}
	function toggleNotif(on) {
		notifier.setEnabled(on);
		setEnabled(notifier.enabled);
	}

	// Cap mirrors the server's set_rules limit (64 rules): what the
	// editor accepts must be what actually syncs (and pushes).
	const addRule = () => {
		if (rules.length >= 64) return;
		onRules([...rules, { id: uuid(), pattern: "", network: "" }]);
	};
	const updateRule = (i, patch) => onRules(rules.map((r, j) => (j === i ? { ...r, ...patch } : r)));
	const removeRule = (i) => onRules(rules.filter((_, j) => j !== i));

	return (
		<div class="search-scrim" aria-hidden="true" onClick={(e) => e.target === e.currentTarget && onClose()}>
			<div class="settings-panel">
				<div class="settings-head">
					<div class="settings-title">Settings</div>
					<button type="button" class="search-close" onClick={onClose} title="Close (Esc)">✕</button>
				</div>
				<div class="settings-body scroll">
					<section class="settings-section">
						<div class="settings-label">Appearance</div>
						<div class="pref-row">
							<span class="pref-name">Theme</span>
							<Seg
								value={prefs.theme}
								options={["system", "dark", "light"]}
								labels={["System", "Dark", "Light"]}
								onPick={(theme) => onPrefs({ ...prefs, theme })}
							/>
						</div>
						<div class="pref-row">
							<span class="pref-name">Accent</span>
							<div class="swatches">
								{ACCENTS.map((a) => (
									<button
										type="button"
										key={a}
										class={"swatch" + (a === prefs.accent ? " on" : "")}
										style={{ background: `rgb(${ACCENT_RGB[a]})` }}
										title={a}
										onClick={() => onPrefs({ ...prefs, accent: a })}
									/>
								))}
							</div>
						</div>
						<NickColorsRow prefs={prefs} onPrefs={onPrefs} />
						<div class="pref-row">
							<span class="pref-name">Text size</span>
							<Seg
								value={prefs.textSize}
								options={["sm", "md", "lg", "xl"]}
								labels={["S", "M", "L", "XL"]}
								onPick={(textSize) => onPrefs({ ...prefs, textSize })}
							/>
						</div>
						<div class="pref-row">
							<span class="pref-name">Density</span>
							<Seg
								value={prefs.density}
								options={["compact", "cozy", "comfortable"]}
								labels={["Compact", "Cozy", "Comfortable"]}
								onPick={(density) => onPrefs({ ...prefs, density })}
							/>
						</div>
						<div class="pref-row">
							<span class="pref-name">Sidebar width</span>
							<Seg
								value={prefs.sidebarWidth}
								options={["compact", "comfortable", "wide"]}
								labels={["Compact", "Comfortable", "Wide"]}
								onPick={(sidebarWidth) => onPrefs({ ...prefs, sidebarWidth })}
							/>
						</div>
						<div class="pref-row">
							<span class="pref-name">Message font</span>
							<Seg
								value={prefs.msgFont}
								options={["sans", "mono"]}
								labels={["Sans", "Mono"]}
								onPick={(msgFont) => onPrefs({ ...prefs, msgFont })}
							/>
						</div>
						<div class="pref-row">
							<span class="pref-name">Joins &amp; parts</span>
							<Seg
								value={prefs.statusMsgs}
								options={["show", "collapse", "hide"]}
								labels={["Show", "Collapse", "Hide"]}
								onPick={(statusMsgs) => onPrefs({ ...prefs, statusMsgs })}
							/>
						</div>
						<div class="pref-row">
							<span class="pref-name">Join/part detail</span>
							<Seg
								value={prefs.statusHost ? "full" : "simple"}
								options={["simple", "full"]}
								labels={["Simple", "Full"]}
								onPick={(v) => onPrefs({ ...prefs, statusHost: v === "full" })}
							/>
						</div>
						<div class="settings-note">
							Full shows the ident@host on join/part/quit lines — e.g. “nick
							(~user@host) has quit”.
						</div>
					</section>

					<section class="settings-section">
						<div class="settings-label">Timestamps &amp; names</div>
						<div class="pref-row">
							<span class="pref-name">Clock</span>
							<Seg
								value={prefs.clock}
								options={CLOCKS}
								labels={["24-hour", "12-hour"]}
								onPick={(clock) => onPrefs({ ...prefs, clock })}
							/>
						</div>
						<div class="pref-row">
							<span class="pref-name">Seconds</span>
							<Seg
								value={prefs.seconds ? "on" : "off"}
								options={["off", "on"]}
								labels={["Hide", "Show"]}
								onPick={(v) => onPrefs({ ...prefs, seconds: v === "on" })}
							/>
						</div>
						<div class="pref-row">
							<span class="pref-name">AM/PM {prefs.clock === "24" && <span class="pref-hint">(12-hour only)</span>}</span>
							<Seg
								value={prefs.ampm ? "on" : "off"}
								options={["off", "on"]}
								labels={["Hide", "Show"]}
								onPick={(v) => onPrefs({ ...prefs, ampm: v === "on" })}
							/>
						</div>
						<div class="pref-row">
							<span class="pref-name">Nick separator</span>
							<input
								class="pref-input"
								value={prefs.nickSep}
								maxLength={MAX_NICK_SEP}
								placeholder="none"
								aria-label="Character shown after a nick (e.g. a colon)"
								onInput={(e) => onPrefs({ ...prefs, nickSep: e.currentTarget.value })}
							/>
						</div>
						<div class="settings-note">
							Shown after the nick before each message — e.g. a colon renders “AlteredParadox: hello”.
						</div>
						<div class="pref-row">
							<span class="pref-name">Highlight names in messages</span>
							<Seg
								value={prefs.highlightNames ? "on" : "off"}
								options={["off", "on"]}
								labels={["Off", "On"]}
								onPick={(v) => onPrefs({ ...prefs, highlightNames: v === "on" })}
							/>
						</div>
						<div class="settings-note">
							Colors and links nicknames mentioned inside message text (right-click for
							the user menu). The sender’s name is always highlighted.
						</div>
						<div class="pref-row">
							<span class="pref-name">Mode symbols on nicks</span>
							<Seg
								value={prefs.nickPrefixes ? "on" : "off"}
								options={["off", "on"]}
								labels={["Off", "On"]}
								onPick={(v) => onPrefs({ ...prefs, nickPrefixes: v === "on" })}
							/>
						</div>
						<div class="settings-note">
							Prefix a sender’s nick with its channel status (@ for ops, + for voice)
							in the message list.
						</div>
					</section>

					<section class="settings-section">
						<div class="settings-label">Tab title</div>
						<div class="pref-row">
							<span class="pref-name">Unread count</span>
							<Seg
								value={prefs.titleUnread ? "on" : "off"}
								options={["off", "on"]}
								labels={["Off", "On"]}
								onPick={(v) => onPrefs({ ...prefs, titleUnread: v === "on" })}
							/>
						</div>
						<div class="pref-row">
							<span class="pref-name">Active channel name</span>
							<Seg
								value={prefs.titleChannel ? "on" : "off"}
								options={["off", "on"]}
								labels={["Off", "On"]}
								onPick={(v) => onPrefs({ ...prefs, titleChannel: v === "on" })}
							/>
						</div>
						<div class="settings-note">
							What the browser tab shows — e.g. “(3) #channel — ircthing”. The
							favicon badge always shows the unread count.
						</div>
					</section>

					<section class="settings-section">
						<div class="settings-label">Typing indicators</div>
						<div class="pref-row">
							<span class="pref-name">Send when I’m typing</span>
							<Seg
								value={prefs.sendTyping ? "on" : "off"}
								options={["off", "on"]}
								labels={["Off", "On"]}
								onPick={(v) => onPrefs({ ...prefs, sendTyping: v === "on" })}
							/>
						</div>
						<div class="settings-note">
							Tells others in the channel when you’re composing (on servers that
							support it). Off keeps your typing private; you still see theirs.
						</div>
					</section>

					<section class="settings-section">
						<div class="settings-label">Custom CSS</div>
						<div class="settings-note">
							Applied live, on top of the theme. Synced across your devices. {prefsByteLength(prefs).toLocaleString()} / {MAX_PREFS_BYTES.toLocaleString()} bytes.
						</div>
						{prefsError && <div class="cmd-error">{prefsError}</div>}
						<textarea
							class="css-input"
							rows={4}
							spellcheck={false}
							placeholder={":root { --accent-rgb: 219 72 120; }"}
							value={prefs.css}
							onInput={(e) => onPrefs({ ...prefs, css: e.currentTarget.value })}
						/>
					</section>

					{autoAway !== null && (
						<section class="settings-section">
							<div class="settings-label">Presence</div>
							<div class="settings-note">
								ircthing stays connected when you close the page. With this on,
								networks that support it (the draft/pre-away capability) are told
								that nobody is here while no browser is connected — about a
								minute after the last one closes — and that you are back when
								you return. What others then see is the network's decision: a
								bouncer or an always-on account typically shows you as away.
								An away message you set yourself with /away is never touched,
								and networks without the capability are left alone.
							</div>
							<div class="pref-row">
								<span class="pref-name">Report "not here" while no browser is connected</span>
								<Seg
									value={autoAway ? "on" : "off"}
									options={["off", "on"]}
									labels={["Off", "On"]}
									onPick={(v) => toggleAutoAway(v === "on")}
								/>
							</div>
						</section>
					)}

					<section class="settings-section">
						<div class="settings-label">Link previews</div>
						<div class="settings-note">
							Previews and image thumbnails are fetched by the server, each through
							its link's network proxy — a link in a proxied network is previewed
							over that proxy (no IP leak), one in a direct network goes direct.
							Off by default: an auto-fetched preview is a tracking beacon — whoever
							posts a link can tell when you open the buffer. Leave off for zero
							outbound fetches. Applies immediately to new fetches; audio or video
							already playing keeps streaming until you stop it.
						</div>
						{previewsOn !== null && (
							<div class="pref-row">
								<span class="pref-name">Show link previews</span>
								<Seg
									value={previewsOn ? "on" : "off"}
									options={["off", "on"]}
									labels={["Off", "On"]}
									onPick={(v) => togglePreviews(v === "on")}
								/>
							</div>
						)}
						<div class="pref-row">
							<span class="pref-name">Inline audio/video players</span>
							<Seg
								value={prefs.mediaPlayers ? "on" : "off"}
								options={["off", "on"]}
								labels={["Off", "On"]}
								onPick={(v) => onPrefs({ ...prefs, mediaPlayers: v === "on" })}
							/>
						</div>
						<div class="settings-note">
							Show a play button on links to audio and video files. Nothing is
							fetched until you press play; playback then streams through the
							server (same privacy posture as previews — the browser never
							contacts the remote site). Requires link previews to be on.
						</div>
					</section>

					<section class="settings-section">
						<div class="settings-label">History retention</div>
						<div class="settings-note">
							Prune stored message history in the background. 0 = keep forever. Applies
							to the server database (older scrollback beyond the in-memory cache); a
							lower limit prunes promptly.
						</div>
						{retention !== null && (
							<>
								<div class="pref-row">
									<span class="pref-name">Delete after (days)</span>
									<input
										class="pref-input"
										type="number"
										min="0"
										value={retention.days}
										onChange={(e) => saveRetention({ days: retNum(e.currentTarget.value) })}
									/>
								</div>
								<div class="pref-row">
									<span class="pref-name">Max messages per buffer</span>
									<input
										class="pref-input"
										type="number"
										min="0"
										value={retention.max}
										onChange={(e) => saveRetention({ max: retNum(e.currentTarget.value) })}
									/>
								</div>
							</>
						)}
					</section>

					<section class="settings-section">
						<div class="settings-label">Closing conversations</div>
						<div class="pref-row">
							<span class="pref-name">Delete history when closing a conversation</span>
							<Seg
								value={prefs.purgeOnClose ? "on" : "off"}
								options={["off", "on"]}
								labels={["Off", "On"]}
								onPick={(v) => onPrefs({ ...prefs, purgeOnClose: v === "on" })}
							/>
						</div>
						<div class="settings-note">
							Off: closing a channel or DM only removes it from the sidebar — it comes
							back with its full scrollback on new activity. On: closing permanently
							erases its stored history (asks for confirmation first).
						</div>
					</section>

					<section class="settings-section">
						<div class="settings-label">Session</div>
						<div class="settings-note">
							How long a login stays valid before you have to sign in again. Applies
							to new logins.
						</div>
						{sessionDays !== null && (
							<div class="pref-row">
								<span class="pref-name">Stay signed in (days)</span>
								<input
									class="pref-input"
									type="number"
									min="1"
									value={sessionDays}
									onChange={(e) => saveSessionDays(Math.max(1, retNum(e.currentTarget.value)))}
								/>
							</div>
						)}
						<div class="settings-note">
							Signing out invalidates this device’s login immediately (other
							devices stay signed in).
						</div>
						{logoutErr && <div class="cmd-error">Sign out failed — try again.</div>}
						<button type="button" class="btn-accent" onClick={logout}>Sign out</button>
					</section>

					<ChangePassword onRotated={() => setTimeout(() => onLogout?.(), 1200)} />

					<section class="settings-section">
						<div class="settings-label">Notifications</div>
						<NotifControl
							perm={perm} enabled={enabled}
							onEnable={enableNotif} onToggle={toggleNotif}
						/>
						<div class="settings-note">
							Instant alerts for highlights and private messages, shown by
							this tab.
						</div>
						<PushControl pushKey={pushKey} />
						<div class="settings-note">
							Sent by the server if a highlight or private message stays
							unread for ~20 seconds — reaches this device even with the app
							closed. An alert already showing is replaced, not duplicated.
						</div>
					</section>

					<section class="settings-section">
						<div class="settings-label">Highlight keywords</div>
						<div class="settings-note">
							Messages containing these words alert you like a mention. Scope to one
							network or all.
						</div>
						{rules.map((r, i) => (
							<div class="rule-row" key={r.id}>
								<input
									class="rule-input"
									value={r.pattern}
									placeholder="keyword"
									maxLength={256}
									onInput={(e) => {
										// The server caps patterns at 256 BYTES; maxLength
										// counts UTF-16 units, which CJK/emoji exceed well
										// before 256 characters. Refuse the over-byte edit
										// AND snap the field back — a controlled input whose
										// state update was skipped keeps showing the refused
										// text otherwise.
										const v = e.currentTarget.value;
										if (new TextEncoder().encode(v).length > 256) {
											e.currentTarget.value = r.pattern;
											return;
										}
										updateRule(i, { pattern: v });
									}}
									onBlur={(e) => {
										// Trim on blur, not per keystroke (which would eat the
										// space of a multi-word keyword mid-typing); a
										// whitespace-only keyword matches nothing (notify.js).
										const v = e.currentTarget.value;
										if (v !== v.trim()) updateRule(i, { pattern: v.trim() });
									}}
								/>
								<select
									class="rule-net"
									value={r.network}
									onChange={(e) => updateRule(i, { network: e.currentTarget.value })}
								>
									<option value="">All networks</option>
									{netNames.map((n) => (
										<option value={n} key={n}>{n}</option>
									))}
								</select>
								<button type="button" class="rule-remove" onClick={() => removeRule(i)} title="Remove">✕</button>
							</div>
						))}
						<button type="button" class="settings-add" onClick={addRule}>+ Add keyword</button>
					</section>

					<section class="settings-section">
						<div class="settings-label">About</div>
						{about && (about.version || about.rss > 0) && (
							<div class="settings-note about-build">
								{about.version && <span>ircthing {about.version}</span>}
								{about.version && about.rss > 0 && <span> · </span>}
								{about.rss > 0 && <span>{(about.rss / (1024 * 1024)).toFixed(1)} MB memory in use</span>}
							</div>
						)}
						<label class="settings-toggle">
							<input
								type="checkbox"
								checked={prefs.showMemory}
								onChange={(e) => onPrefs({ ...prefs, showMemory: e.currentTarget.checked })}
							/>
							<span>Show live memory use in the sidebar</span>
						</label>
						<div class="settings-note">
							ircthing is free software, licensed under the{" "}
							<a href="/license" target="_blank" rel="noopener noreferrer">
								GNU AGPL v3 or later
							</a>. Get the{" "}
							<a href="/source" target="_blank" rel="noopener noreferrer">
								source code
							</a>{" "}
							for this exact build. Bundled{" "}
							<a href="/third-party-licenses" target="_blank" rel="noopener noreferrer">
								third-party licenses
							</a>.
						</div>
					</section>
				</div>
			</div>
		</div>
	);
}
