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

import { useEffect, useMemo, useRef, useState } from "preact/hooks";
import { movedComposer } from "./irc.js";
import { foldFor, reactedBy } from "./irc.js";
import { sensitiveInput } from "./irc.js";
import { Completer, tabKey } from "./complete.js";
import { modalScrimOpen, typeAnywhereKey } from "./dom.js";
import { menuTrigger } from "./menu.jsx";
import { applyFormat, BOLD, ITALIC, UNDERLINE } from "./format.js";
import { FormatPanel } from "./formatpanel.jsx";
import { InputHistory, isFirstLine, isLastLine } from "./inputhistory.js";
import { applyStatusMode, customNickColor, firstURL, fmtTime, hasReply, highlightNicks, linkify, nickColor, nickSet, parseFormatting, renderable, SERVER_BUFFER, stripFormatting, TypingSender, typingText } from "./irc.js";
import { LinkPreview } from "./preview.jsx";
import { VirtualList } from "./vlist.jsx";
import { typingClock } from "./irc.js"; // own line: the long irc.js import above is edited by several open branches
import { WhoisCard } from "./whois.jsx";
import { estimateMsgHeight } from "./vmath.js";
import { readTimestamp } from "./readts.js";
import { canModerate as mayModerate } from "./memberlist.js";


// MAX_BODY_NODES caps the DOM nodes ONE message may render across all passes
// (formatting runs, <br>, links, nick spans). The formatting-run cap alone
// doesn't bound this: nick highlighting can split a single run into thousands
// of spans, and a visible message is re-diffed on every composer keystroke. A
// message's text is already clamped to 16 KiB by the store, so the true ceiling
// is ~16-25k nodes; 4000 is far above any real message yet caps the adversarial
// case. Past it, the remainder renders as one plain text node.
const MAX_BODY_NODES = 4000;

// pushBodyText appends one non-link text segment to `out`: plain text unless
// nick highlighting is on (nicks map present), in which case known nicks
// mentioned in the text become colored, clickable spans with the user menu.
// It decrements the shared node budget; when the budget runs out mid-segment
// the untouched tail is appended as one plain string (never dropped).
function pushBodyText(out, budget, text, nicks, colorOf, onNick, keyBase) {
	if (!nicks) {
		out.push(text);
		budget.n--;
		return;
	}
	const parts = highlightNicks(text, nicks);
	for (let i = 0; i < parts.length; i++) {
		if (budget.n <= 0) {
			out.push(parts.slice(i).map((p) => p.text).join(""));
			return;
		}
		const p = parts[i];
		out.push(p.nick
			? (
				<span
					key={keyBase + "n" + i}
					class="body-nick has-menu"
					style={{ color: colorOf(p.nick) }}
					{...menuTrigger((x, y) => onNick(p.nick, x, y))}
				>{p.text}</span>
			)
			: p.text);
		budget.n--;
	}
}

// fmtWrap wraps a run's rendered inner content in a span carrying its mIRC
// formatting. An unstyled run renders inline with no wrapper (the common case).
// Every style value comes from the fixed palette or a boolean, so there is no
// injection surface (and Preact escapes the text content).
function fmtWrap(run, inner, key) {
	if (!run.bold && !run.italic && !run.underline && !run.strike && !run.mono && !run.reverse && run.fg == null && run.bg == null) {
		return inner;
	}
	let { fg, bg } = run;
	if (run.reverse) { // swap fg/bg, falling back to the theme defaults
		[fg, bg] = [bg ?? "var(--bg)", fg ?? "var(--text)"];
	}
	const style = {};
	if (fg != null) style.color = fg;
	if (bg != null) { style.background = bg; style.padding = "0 2px"; style.borderRadius = "3px"; }
	if (run.bold) style.fontWeight = "700";
	if (run.italic) style.fontStyle = "italic";
	if (run.mono) style.fontFamily = "var(--mono-font)";
	const deco = [run.underline && "underline", run.strike && "line-through"].filter(Boolean).join(" ");
	if (deco) style.textDecoration = deco;
	return <span key={key} class="fmt" style={style}>{inner}</span>;
}

// renderRun renders one formatting run's inner nodes under the shared node
// budget, resolving <br/>, links, and nick mentions within each \n-delimited
// segment. Returns { inner, truncated }: truncated means the budget ran out
// partway, so the caller drops the partial and re-emits the whole run as plain
// text (no styling, but no text lost).
function renderRun(run, ri, budget, nicks, colorOf, onNick) {
	const inner = [];
	const lines = run.text.split("\n");
	for (let pi = 0; pi < lines.length; pi++) {
		if (pi > 0) {
			if (budget.n <= 0) return { inner, truncated: true };
			inner.push(<br key={ri + "-br-" + pi} />);
			budget.n--;
		}
		for (const [si, seg] of linkify(lines[pi]).entries()) {
			if (budget.n <= 0) return { inner, truncated: true };
			const kp = ri + "-" + pi + "-" + si;
			if (seg.link) {
				inner.push(<a key={kp} href={seg.text} target="_blank" rel="noopener noreferrer">{seg.text}</a>);
				budget.n--;
			} else {
				pushBodyText(inner, budget, seg.text, nicks, colorOf, onNick, kp + "-");
			}
		}
	}
	return { inner, truncated: false };
}

function Body({ text, nicks, colorOf, onNick }) {
	// Parse mIRC formatting ONCE across the WHOLE message so the styled-run cap
	// (MAX_FMT_RUNS) bounds the entire body — splitting per line first would let a
	// hostile many-line body multiply the cap by the line count. draft/multiline
	// newlines survive as plain text inside runs and become <br/> at render;
	// links and nick mentions resolve within each \n-delimited run segment.
	const runs = parseFormatting(text);
	const budget = { n: MAX_BODY_NODES }; // shared across every run/line/segment
	const out = [];
	let ri = 0;
	for (; ri < runs.length && budget.n > 0; ri++) {
		const { inner, truncated } = renderRun(runs[ri], ri, budget, nicks, colorOf, onNick);
		// On truncation, leave ri ON this run (no push, no advance): the plain-text
		// tail below re-includes it whole (unstyled but complete) — nothing dropped
		// or duplicated.
		if (truncated) break;
		out.push(fmtWrap(runs[ri], inner, ri));
	}
	if (ri < runs.length) {
		// Node budget spent by an adversarial body: everything still unprocessed
		// (including the run we broke out of) renders as ONE plain text node.
		out.push(runs.slice(ri).map((r) => r.text).join(""));
	}
	return out;
}

function SysRow({ ev, r, focused, timeFmt }) {
	return (
		<div class={"sys-row" + (r.kind === "redacted" ? " redacted" : "") + (focused ? " flash" : "")}>
			<span class="msg-time">{fmtTime(ev.time, timeFmt)}</span>
			<span class={"sys-mark " + r.markClass}>{r.mark}</span>
			{/* System rows (part/quit/kick reasons, TOPIC) are never colour-
			    rendered, so strip mIRC codes rather than leak their digits. */}
			<span class="sys-text">{stripFormatting(r.text)}</span>
		</div>
	);
}

// A folded run of join/part/quit/nick lines; clicking toggles the run.
// The Lounge look: no timestamp, left-aligned, chevron trailing; the
// expanded lines render as ordinary status rows below it.
function CollapsedRow({ ev, onToggle }) {
	return (
		<div class="sys-row collapse-row">
			<button type="button" class="sys-toggle" onClick={() => onToggle(ev.collapse)}>
				{ev.summary} <span class="sys-chevron">{ev.expanded ? "▾" : "▸"}</span>
			</button>
		</div>
	);
}

// Row dispatches by event kind; a real message renders via MsgRow.
function Row({ ev, selfNick, colorOf, focused, isHighlight, onRedact, canModerate, onNick, onToggle, nicks, userhosts, statusHost, memberPrefixes, timeFmt, nickSep, previews, reply }) {
	if (ev.whois) return <WhoisCard whois={ev.whois} focused={focused} />;
	if (ev.collapse) return <CollapsedRow ev={ev} onToggle={onToggle} />;
	const r = renderable(ev, statusHost);
	if (r.kind === "system" || r.kind === "redacted") {
		return <SysRow ev={ev} r={r} focused={focused} timeFmt={timeFmt} />;
	}
	return (
		<MsgRow
			ev={ev} r={r} selfNick={selfNick} colorOf={colorOf} focused={focused}
			isHighlight={isHighlight} onRedact={onRedact} canModerate={canModerate} onNick={onNick} nicks={nicks} userhosts={userhosts}
			memberPrefixes={memberPrefixes}
			timeFmt={timeFmt} nickSep={nickSep} previews={previews} reply={reply}
		/>
	);
}

// RowNick is the nick column: colored, right-click menu, optional leading
// mode symbol ("@nick", the nickPrefixes pref) and trailing separator
// ("AlteredParadox:").
function RowNick({ sender, color, label, sep, onNick, userhost, prefix }) {
	return (
		<span
			class={"msg-nick" + (sender ? " has-menu" : "")}
			style={{ color }}
			title={userhost ? `${sender} (${userhost})` : sender}
			{...(sender ? menuTrigger((x, y) => onNick(sender, x, y)) : {})}
		>{prefix && <span class="msg-nick-mode">{prefix}</span>}{label}{sep}</span>
	);
}

// RowBody is the message text column: an action leads with the sender, a
// bot chip, then the (multiline-aware) body.
function RowBody({ r, color, sender, onNick, nicks, colorOf }) {
	return (
		<div class={"msg-body" + (r.kind === "action" ? " action" : "") + (r.kind === "notice" ? " notice" : "")}>
			{r.kind === "action" && (
				<span class="has-menu" style={{ color, fontWeight: 600 }} {...menuTrigger((x, y) => onNick(sender, x, y))}>{sender} </span>
			)}
			{r.bot && <span class="bot-chip" title="flagged as a bot">bot</span>}
			{r.oper && <span class="bot-chip" title={"IRC operator" + (r.oper === true ? "" : ` (${r.oper})`)}>oper</span>}
			{r.private && <span class="bot-chip" title="Sent to you privately; shown here because the sender tagged it as belonging to this channel">private</span>}
			<Body text={r.text} nicks={nicks} colorOf={colorOf} onNick={onNick} />
		</div>
	);
}

// Reactions (+draft/react): the chips under a message, per the mockup — the
// reaction and how many gave it, highlighted when we are among them. A
// click toggles our own.
const QUICK_REACTIONS = ["👍", "❤️", "😂", "🎉", "😮", "😢", "👀", "✅"];

// REACTIONS_PX is the height the chip row adds to a message row (5px gap +
// one 22px line of chips; see .msg-reactions) — what the estimator adds for
// an unmeasured row. A row whose chips wrap is corrected on measurement.
export const REACTIONS_PX = 27;

// actSlot positions a hover control n slots in from the row's right edge.
const actSlot = (n) => ({ right: 12 + 26 * n + "px" });

function Reactions({ ev, selfNick, onReact, fold }) {
	return (
		<div class="msg-reactions">
			{ev.reactions.map((r) => {
				const mine = reactedBy(r.nicks, selfNick, fold);
				return (
					<button
						type="button" key={r.reaction} class={"react-chip" + (mine ? " mine" : "")}
						title={r.nicks.join(", ")} disabled={!onReact}
						onClick={() => onReact(ev.msgid, r.reaction, mine)}
					>
						<span class="react-emoji">{r.reaction}</span>
						<span class="react-count">{r.nicks.length}</span>
					</button>
				);
			})}
		</div>
	);
}

// REPLY_HEADER_PX is the fixed height of the reply header line (see
// .msg-reply in the stylesheet). Fixed so the row-height estimator can add
// it exactly for a row it has not measured.
export const REPLY_HEADER_PX = 18;

// excerptOf is the one-line summary of a message shown where it is quoted:
// in a reply header and in the composer's "replying to" chip.
function excerptOf(ev) {
	if (!ev) return "";
	if (ev.redacted) return "deleted message";
	return stripFormatting(displayText(ev, false)).replace(/\s+/g, " ").slice(0, 160);
}

// ReplyHeader is the line above a reply (+reply client tag): who and what
// it answers, in place — the reply stays where it is chronologically — and
// a click jumps to the original. A parent that is not loaded is still
// reachable: the jump asks the server for the window around its msgid.
function ReplyHeader({ msgid, reply, colorOf }) {
	const parent = reply?.byMsgid?.get(msgid);
	return (
		<button type="button" class="msg-reply" title="Show the message this replies to" onClick={() => reply?.onJump?.(msgid, parent)}>
			<span class="msg-reply-mark">↪</span>
			{parent
				? <><span class="msg-reply-nick" style={{ color: colorOf(parent.sender) }}>{parent.sender}</span> {excerptOf(parent)}</>
				: "an earlier message"}
		</button>
	);
}

function MsgRow({ ev, r, selfNick, colorOf, focused, isHighlight, onRedact, canModerate, onNick, nicks, userhosts, memberPrefixes, timeFmt, nickSep, previews, reply }) {
	const self = selfNick && ev.sender === selfNick;
	const mention = !self && isHighlight(r.text);
	// One preview per message (the first link), only for real messages.
	const link = r.kind === "msg" || r.kind === "action" ? firstURL(r.text) : "";
	// Own messages wear the accent unless the user picked a color for their
	// own nick — an explicit choice outranks the "this one is me" default.
	const color = colorOf(ev.sender, self ? "var(--accent)" : "");
	// Own messages can be deleted, and so can anyone's while we hold status
	// in the channel (message-redaction: "clients SHOULD allow users to
	// attempt to delete any message"). The server decides authorization.
	// Not on a +channel-context row: it was sent privately, so a REDACT
	// naming the channel it is shown in is the wrong request, and status in
	// that channel gives no say over a private message.
	const canRedact = (self || canModerate) && ev.msgid && onRedact && !r.private;
	// Actions show "*" in the nick column (the sender leads the body); a
	// real nick can carry a user-chosen separator ("AlteredParadox:").
	const isAction = r.kind === "action";
	const nickLabel = isAction ? "*" : ev.sender;
	const sep = !isAction && ev.sender ? (nickSep || "") : "";
	// Channel mode symbol (@, +, …) in front of the nick — only for real nicks
	// (an action already leads with "*"), and only when memberPrefixes is
	// supplied (the nickPrefixes pref is on and the sender is on the roster).
	const modePrefix = !isAction && ev.sender ? memberPrefixes?.get(ev.sender.toLowerCase()) || "" : "";
	// Hover controls sit in slots from the right edge: delete (when
	// allowed), then reply, then add-reaction.
	// Neither on a +channel-context row: it was sent to us privately, and a
	// reply or reaction from here would go to the whole channel it is shown
	// in, naming the private message.
	const canReply = !!(reply?.onReply && ev.msgid) && !r.private;
	const canReact = !!(reply?.onReact && ev.msgid) && !r.private;
	const replySlot = canRedact ? 1 : 0;
	const [picking, setPicking] = useState(false);
	return (
		<div class={"msg-row" + (mention ? " mention" : "") + (focused ? " flash" : "")} onMouseLeave={picking ? () => setPicking(false) : undefined}>
			{r.reply && <ReplyHeader msgid={r.reply} reply={reply} colorOf={colorOf} />}
			<span class="msg-time">{fmtTime(ev.time, timeFmt)}</span>
			<RowNick sender={ev.sender} color={color} label={nickLabel} sep={sep} onNick={onNick} userhost={userhosts?.get(ev.sender?.toLowerCase())} prefix={modePrefix} />
			<RowBody r={r} color={color} sender={ev.sender} onNick={onNick} nicks={nicks} colorOf={colorOf} />
			{ev.reactions?.length > 0 && <Reactions ev={ev} selfNick={selfNick} onReact={r.private ? null : reply?.onReact} fold={reply?.fold} />}
			{canReply && (
				<button type="button" class="msg-act" style={actSlot(replySlot)} title={`Reply to ${ev.sender}`} onClick={() => reply.onReply(ev)}>↩</button>
			)}
			{canReact && (
				<button type="button" class="msg-act" style={actSlot(replySlot + (canReply ? 1 : 0))} title="Add reaction" aria-expanded={picking} onClick={() => setPicking(!picking)}>☺</button>
			)}
			{canReact && picking && (
				<div class="react-pick" onKeyDown={(e) => e.key === "Escape" && setPicking(false)}>
					{QUICK_REACTIONS.map((emoji) => (
						<button
							type="button" key={emoji} class="react-pick-btn" title={`React with ${emoji}`}
							onClick={() => {
								setPicking(false);
								reply.onReact(ev.msgid, emoji, false);
							}}
						>{emoji}</button>
					))}
				</div>
			)}
			{canRedact && (
				<button type="button" class="msg-redact" title={self ? "Delete message" : `Delete ${ev.sender}'s message (channel operator)`} onClick={() => onRedact(ev.msgid)}>⌫</button>
			)}
			{/* Previews wrap to their own full-width line, left-aligned under
			    the timestamp rather than indented into the body column.
			    `previews` is the server switch — off means no fetch at all. */}
			{link && previews === true && <div class="msg-media"><LinkPreview url={link} net={ev.network} /></div>}
		</div>
	);
}

// The height estimate has to be based on the text the row RENDERS. ev.raw is
// the full IRC line — tags, source mask, command, target — and for a typical
// message it runs 4-5x longer than the body that ends up on screen, so
// estimating from it made every row tens of pixels too tall. Compounded over a
// prepended page that pushed the rendered window clean off the bottom of the
// viewport, leaving the lower half of the screen blank while scrolling.
//
// Memoized per event object: Geometry rebuilds its offset table by walking
// EVERY loaded row (50k+), so this must be O(1) on repeat. Events are
// immutable — a redaction or an edit produces a new object — so identity is a
// sound cache key, and a WeakMap lets trimmed-away rows be collected.
// One cache per statusHost setting: the "full join/part details" pref appends
// "(~ident@host)" to every presence line, which is a whole extra rendered line
// on a phone. Both forms stay reachable across a toggle, so they can't share
// one slot.
const renderedText = [new WeakMap(), new WeakMap()];
function displayText(ev, statusHost) {
	const cache = renderedText[statusHost ? 1 : 0];
	let t = cache.get(ev);
	if (t === undefined) {
		t = renderable(ev, statusHost).text || "";
		cache.set(ev, t);
	}
	return t;
}

// topNote is what sits above the first row. Once the locally stored
// history is exhausted it either offers to fetch more from the IRC server
// (draft/chathistory BEFORE — an explicit action, never tied to scrolling),
// reports that fetch in progress, or marks the true beginning.
function topNote(msgs, count, onFetchOlder) {
	if (!msgs?.loaded) return <div class="top-note">loading…</div>;
	if (!msgs.reachedTop || !count) return null;
	if (msgs.olderPending) return <div class="top-note">fetching older history from the server…</div>;
	if (msgs.upstreamMore) {
		return (
			<div class="top-note">
				<button type="button" class="top-more" onClick={onFetchOlder}>Load older history from the server</button>
			</div>
		);
	}
	return <div class="top-note">beginning of history</div>;
}

// makeEstimate builds the row-height estimator for the current preferences.
// `metrics` is the row geometry the list measured off the live stylesheet
// (width, line height, padding, glyph advance, prefix width), so the estimate
// tracks the viewport and the font/text-size/density settings rather than one
// hard-coded desktop guess.
function makeEstimate(statusHost) {
	return (ev, metrics) => {
		if (ev.whois) return 200;
		if (ev.collapse) return 28;
		return estimateMsgHeight(displayText(ev, statusHost), metrics) +
			(hasReply(ev.raw) ? REPLY_HEADER_PX : 0) + (ev.reactions?.length ? REACTIONS_PX : 0);
	};
}

// Chat renders the active buffer: virtualized scrollback plus composer.
// completionNicks feeds tab-completion (channel roster, or the query
// counterpart).
// composerPlaceholder is the composer's hint text. The server buffer is not
// an IRC target, so it advertises commands instead of "Message *".
function composerPlaceholder(connected, buffer) {
	if (!connected) return "disconnected — reconnecting…";
	if (buffer === SERVER_BUFFER) return "/msg NickServ help, /nick, /join … (commands only)";
	return `Message ${buffer || ""}`;
}

export function Chat({ buf, msgs, selfNick, theme, nickColors, tailNav, connected, error, typers, focusId, completionNicks, ignoredNicks, statusMode, statusHost, timeFmt, nickSep, previews, highlightNames, userhosts, nickPrefixes, memberPrefixes, layoutKey, composerApi, isHighlight, onSend, onLoadOlder, onReloadTail, onRead, onTyping, onRedact, onNick, onReplyJump, onReact, renamed, casemapping }) {
	// We hold status (halfop or above) in this channel, so the server may
	// let us delete other people's messages too — see MsgRow.canRedact.
	const canModerate = mayModerate(memberPrefixes?.get((selfNick || "").toLowerCase()));
	// colorOf(nick, fallback) resolves a nick to the color it renders in:
	// the user's per-nick override if there is one, else `fallback` when the
	// caller has a special case (own messages use the accent), else the
	// deterministic hash. Threaded down the row tree in place of the raw
	// theme, which is all the tree ever used it for.
	const colorOf = useMemo(
		() => (nick, fallback) => customNickColor(nick, nickColors) || fallback || nickColor(nick, theme),
		[theme, nickColors],
	);
	// Lookup for in-body nick highlighting (Settings toggle): channel roster
	// minus our own nick. Null when off, so the row renderer skips the scan.
	const nickHi = useMemo(
		() => (highlightNames ? nickSet(completionNicks, selfNick) : null),
		[highlightNames, completionNicks, selfNick],
	);
	// statusHost changes what a presence line renders, so it changes how tall
	// the row is. It is part of layoutKey too, which drops the now-stale
	// measurements; this keeps the ESTIMATES for everything not on screen
	// honest at the same time.
	const rowEstimate = useMemo(() => makeEstimate(statusHost), [statusHost]);
	// Per-buffer drafts: keep half-typed text with its own buffer so a
	// switch swaps the composer contents instead of carrying text into —
	// and letting Enter send it to — the wrong channel.
	const [drafts, setDrafts] = useState(() => new Map());
	const activeDraftKey = buf?.key;
	const activeDraftKeyRef = useRef(activeDraftKey);
	activeDraftKeyRef.current = activeDraftKey;
	const draft = drafts.get(activeDraftKey) || "";
	// The message being replied to, per buffer like the draft it belongs
	// with: { msgid, nick, text }. Sent as +reply with the next message.
	const [replies, setReplies] = useState(() => new Map());
	// A channel renamed while a message is being written: the buffer's key
	// changes, and the unfinished message and the selected reply — both kept
	// by key — go with it instead of being left behind under a name that no
	// longer exists. `renamed` is the latest { from, to } pair of keys, also
	// for a buffer that is not the active one.
	useEffect(() => {
		if (!renamed || renamed.from === renamed.to) return;
		// As one unit (see movedComposer): the draft and its reply target
		// are never mixed between the two buffers.
		const [d, r] = movedComposer(drafts, replies, renamed.from, renamed.to);
		if (d !== drafts) setDrafts(d);
		if (r !== replies) setReplies(r);
	}, [renamed]);
	const replyTo = replies.get(activeDraftKey) || null;
	const setReplyFor = (key, value) => setReplies((old) => {
		const next = new Map(old);
		if (value) next.set(key, value);
		else next.delete(key);
		return next;
	});
	const pinned = useRef(true);
	const loadingOlder = useRef(false);
	// Tab cycles candidates; fresh state per buffer.
	const completer = useMemo(() => new Completer(), [buf?.key]);
	// Up/Down recall of sent messages. One instance for the session (the
	// module keeps per-buffer state internally, so switching buffers keeps
	// each buffer's history); in-memory only, gone on reload.
	const inputHistory = useMemo(() => new InputHistory(), []);
	// The mIRC-formatting popover (format button / Alt+F).
	const [fmtOpen, setFmtOpen] = useState(false);
	const list = msgs?.list || [];
	const last = list[list.length - 1];
	// Max server-stamped time, excluding browser-clock-stamped local info
	// rows — see readTimestamp for why both matter. Monotonic under budget
	// trims (they drop the oldest).
	const readTS = useMemo(() => readTimestamp(list), [list]);
	// Reply plumbing for the rows: the loaded messages by msgid (to show
	// what a reply answers), the jump to a parent, and — where a message can
	// be sent at all — starting a reply.
	const canReply = connected && buf?.buffer !== SERVER_BUFFER;
	const replyCtl = useMemo(() => {
		// Ignored senders are left out: a reply to one of them must not
		// quote their nick and words in its header just because the message
		// is loaded — that is what ignoring them hides. (The header then
		// reads as a reply to a message not shown; jumping to it still works.)
		const hidden = new Set((ignoredNicks || []).map((n) => n.toLowerCase()));
		const byMsgid = new Map();
		for (const e of list) {
			if (e.msgid && !(hidden.size && e.sender && hidden.has(e.sender.toLowerCase()))) byMsgid.set(e.msgid, e);
		}
		return {
			byMsgid,
			onJump: onReplyJump,
			onReply: canReply
				? (ev) => {
					setReplyFor(buf.key, { msgid: ev.msgid, nick: ev.sender, text: excerptOf(ev) });
					taRef.current?.focus();
				}
				: null,
			// (msgid, reaction, remove): add our reaction, or withdraw it.
			onReact: canReply ? onReact : null,
			// Nicks are compared as the network compares them (who gave a
			// reaction: see reactedBy).
			fold: foldFor(casemapping),
		};
	}, [list, canReply, buf?.key, onReplyJump, onReact, (ignoredNicks || []).join("\n"), casemapping]);

	// The composer's chip quotes the parent as it is NOW, not as it was when
	// Reply was clicked: once the message has been deleted its text must not
	// live on here. The deletion is also written back into the saved chip,
	// so it stays scrubbed when the parent is no longer loaded.
	const replyParent = replyTo ? replyCtl.byMsgid.get(replyTo.msgid) : null;
	const replyExcerpt = replyParent ? excerptOf(replyParent) : replyTo?.text || "";
	useEffect(() => {
		if (replyTo && replyParent?.redacted && replyTo.text !== excerptOf(replyParent)) {
			setReplyFor(activeDraftKey, { ...replyTo, text: excerptOf(replyParent) });
		}
	}, [replyTo, replyParent]);
	// Hide ignored senders from view (they are still stored, so
	// un-ignoring reveals them live). Zero cost when nobody is ignored.
	const ignoreKey = (ignoredNicks || []).join("\n");
	// Expanded collapse runs, tracked by a member event id (see
	// applyStatusMode): a run stays open across growth at either end.
	const [expanded, setExpanded] = useState(() => new Set());
	useEffect(() => setExpanded(new Set()), [buf?.key]);
	const toggleRun = (run) => setExpanded((old) => {
		const next = new Set(old);
		const open = run.find((e) => next.has(e.id));
		if (open) next.delete(open.id); // collapse: drop whichever member opened it
		else next.add(run[run.length - 1].id); // expand: anchor on the last event
		return next;
	});
	const shown = useMemo(() => {
		let out = list;
		if (ignoreKey) {
			const set = new Set(ignoreKey.split("\n"));
			// Always keep the jump target (a search result can be from an
			// ignored sender — ignores are client-only, FTS is not). Filtering
			// it out would leave the jump with no row to scroll to, so the
			// buffer silently snaps back to its live tail.
			out = out.filter((ev) => ev.id === focusId || !ev.sender || !set.has(ev.sender.toLowerCase()));
		}
		return applyStatusMode(out, statusMode || "show", expanded);
	}, [list, ignoreKey, statusMode, expanded, focusId]);

	// Typing notifications, one sender per buffer; the previous buffer's
	// session ends with "done" when switching away mid-draft.
	const onTypingRef = useRef(onTyping);
	onTypingRef.current = onTyping;
	const typing = useMemo(() => {
		// Capture THIS buffer's identity: the teardown "done" fires after
		// the active buffer has advanced, so it must carry the buffer it
		// was created for, not whatever is active when it runs.
		const net = buf?.network, name = buf?.buffer;
		return new TypingSender((state) => {
			// The server buffer is not an IRC target: nobody to tell.
			if (name !== SERVER_BUFFER) onTypingRef.current(state, net, name);
		});
	}, [buf?.key]);
	// One throttle clock per target, shared by every sender made for it (the
	// memo above makes a new sender on each buffer switch). Idempotent: the
	// same key always yields the same clock.
	typing.shared = typingClock(buf?.key || "");
	const pauseTimer = useRef(null);
	useEffect(() => () => {
		clearTimeout(pauseTimer.current);
		typing.done();
	}, [typing]);

	// Imperative composer prefill (context-menu "edit topic").
	const taRef = useRef(null);
	useEffect(() => {
		if (!composerApi) return;
		const api = {
			// The caller must name the destination. An async topic fetch for A
			// must never place its text into whichever buffer happens to be active
			// when it resolves.
			prefill: (key, text) => {
				if (!key) return;
				setDrafts((old) => {
					const next = new Map(old);
					next.set(key, text);
					return next;
				});
				requestAnimationFrame(() => {
					if (activeDraftKeyRef.current !== key) return;
					const el = taRef.current;
					if (el) {
						el.focus();
						el.setSelectionRange(text.length, text.length);
					}
				});
			},
		};
		composerApi.current = api;
		return () => {
			if (composerApi.current === api) composerApi.current = null;
		};
	}, [composerApi]);

	function draftChanged(text) {
		const key = activeDraftKey;
		if (!key) return;
		setDrafts((old) => {
			const next = new Map(old);
			if (text) next.set(key, text);
			else next.delete(key);
			return next;
		});
		typing.input(text);
		clearTimeout(pauseTimer.current);
		pauseTimer.current = setTimeout(() => typing.pause(text), 5000);
	}

	function nearTop() {
		if (loadingOlder.current || msgs?.reachedTop || !list.length) return;
		loadingOlder.current = true;
		// onLoadOlder handles its own failure; this only clears the flag.
		void Promise.resolve(onLoadOlder()).finally(() => {
			loadingOlder.current = false;
		});
	}

	const markRead = () => {
		if (readTS && pinned.current && document.hasFocus()) onRead(readTS);
	};
	useEffect(() => {
		markRead();
		window.addEventListener("focus", markRead);
		return () => window.removeEventListener("focus", markRead);
	}, [last?.id, buf?.key]);

	// Type-anywhere (The Lounge behaviour): a printable keystroke while
	// focus isn't in a text field routes into the composer, so the user can
	// click around the UI — or return to the tab — and just start typing
	// without clicking the box first. The triggering key is not consumed
	// (no preventDefault), so it lands in the now-focused textarea.
	useEffect(() => {
		const onKey = (e) => {
			const el = taRef.current;
			if (!el || el.disabled) return;
			const active = document.activeElement;
			if (active === el || !typeAnywhereKey(e, active)) return;
			// A modal overlay (settings, search, switcher, network form,
			// context menu, mobile drawer) is open — don't yank focus into the
			// composer behind it and silently accumulate a hidden draft. Test
			// actual visibility, not mere DOM presence: the side/right scrims
			// are always rendered on desktop but display:none there (they are
			// modal only at mobile breakpoints), and querySelector ignores CSS
			// display — matching them would kill type-anywhere on desktop.
			if (modalScrimOpen()) return;
			el.focus();
		};
		document.addEventListener("keydown", onKey);
		return () => document.removeEventListener("keydown", onKey);
	}, []);

	function submit(e) {
		e.preventDefault();
		const raw = draft; // untrimmed keyed-draft snapshot
		const text = raw.trim();
		if (!text || !connected) return;
		const key = buf?.key;
		clearTimeout(pauseTimer.current);
		typing.messageSent();
		// Clear the composer only once the send is ACCEPTED, so a rejected
		// send (parse error, full queue, mid-send disconnect) keeps the typed
		// text instead of silently dropping it. Clear the buffer we sent from
		// (a /msg or /join may have switched the active buffer), and guard on
		// equality against the UNTRIMMED snapshot so text the user kept typing
		// while waiting isn't clobbered — and so a draft with surrounding
		// whitespace (e.g. "hi " from a mobile keyboard) still clears.
		const answering = replies.get(key) || null;
		Promise.resolve(onSend(text, key, answering ? { replyTo: answering.msgid } : undefined))
			.then(() => {
				// The reply went with this message; the next one is a fresh
				// message (unless the user picked another in the meantime).
				setReplies((old) => {
					if (old.get(key) !== answering || !answering) return old;
					const next = new Map(old);
					next.delete(key);
					return next;
				});
				// Record in Up/Down history only once the send is ACCEPTED —
				// same rule as clearing — so a rejected line isn't recallable
				// as if it had been sent. Commands count as entries too.
				// ...except what was said to services: a password must not
				// come back at the press of Up.
				if (!sensitiveInput(text, key.split("\n")[1])) inputHistory.push(key, text);
				setDrafts((old) => {
					if (old.get(key) !== raw) return old;
					const next = new Map(old);
					next.delete(key);
					return next;
				});
			})
			.catch(() => {});
	}

	// applyFmt inserts a formatting toggle at the composer's current
	// selection (wrapping it if non-empty) and restores focus + the computed
	// selection. Shared by the Ctrl+B/I/U shortcuts and the format panel.
	function applyFmt(code) {
		const ta = taRef.current;
		if (!ta || ta.disabled) return;
		const r = applyFormat(ta.value, ta.selectionStart, ta.selectionEnd, code);
		draftChanged(r.text);
		requestAnimationFrame(() => {
			ta.focus();
			ta.setSelectionRange(r.selStart, r.selEnd);
		});
	}

	// Ctrl/Cmd+B/I/U insert mIRC formatting toggles. Strikethrough/monospace/
	// colours live in the format panel only (no conflict-free chords; Ctrl+S
	// stays the browser's). Ctrl+K is NOT handled here — it must fall through
	// to the global channel-switcher shortcut.
	function handleFormatShortcut(e) {
		if (!(e.ctrlKey || e.metaKey) || e.altKey || e.shiftKey) return false;
		const k = e.key.toLowerCase();
		let code = null;
		if (k === "b") code = BOLD;
		else if (k === "i") code = ITALIC;
		else if (k === "u") code = UNDERLINE;
		// Any other Ctrl/Cmd chord falls through
		// (Ctrl+Enter must still reach the send branch).
		if (!code) return false;
		e.preventDefault(); // Ctrl+U is view-source etc.
		applyFmt(code);
		return true;
	}

	// Alt+F toggles the format panel (free in-app: the global shortcuts only
	// use Alt+arrows; browsers' Alt+F menus honour preventDefault).
	function handleFormatPanelToggle(e) {
		if (!e.altKey || e.ctrlKey || e.metaKey || e.key.toLowerCase() !== "f") return false;
		e.preventDefault();
		setFmtOpen((o) => !o);
		return true;
	}

	// Plain Up/Down recall sent-message history — but only from the FIRST line
	// (Up) / LAST line (Down) with no selection, so arrows inside a multiline
	// draft keep their native line movement. A null from navigate also falls
	// through to the native caret move. Down while typing a fresh draft clears
	// the composer (and past the newest entry it clears too — Down at the
	// bottom always ends empty).
	function handleHistoryNav(e) {
		if (e.key !== "ArrowUp" && e.key !== "ArrowDown") return false;
		if (e.ctrlKey || e.metaKey || e.altKey || e.shiftKey) return false;
		const ta = e.currentTarget;
		if (ta.selectionStart !== ta.selectionEnd) return true;
		const dir = e.key === "ArrowDown" ? 1 : -1;
		const atEdge = dir < 0
			? isFirstLine(ta.value, ta.selectionStart)
			: isLastLine(ta.value, ta.selectionEnd);
		if (!atEdge) return true;
		const r = inputHistory.navigate(activeDraftKey, dir, ta.value);
		if (!r) return true;
		e.preventDefault();
		draftChanged(r.text);
		requestAnimationFrame(() => ta.setSelectionRange(r.text.length, r.text.length));
		return true;
	}

	// Tab completes commands/emoji/nicks and cycles on repeat; Shift+Tab
	// cycles backwards. With nothing to complete the key is NOT consumed,
	// so Tab/Shift+Tab still move focus out of the box (tabKey).
	function handleTabComplete(e) {
		const ta = e.currentTarget;
		const r = tabKey(e, completer, { nicks: completionNicks || [] });
		if (!r) return false;
		draftChanged(r.text);
		requestAnimationFrame(() => ta.setSelectionRange(r.caret, r.caret));
		return true;
	}

	// Enter sends; Shift+Enter inserts a newline (multiline).
	function handleComposerEnter(e) {
		if (e.key === "Enter" && !e.shiftKey) {
			e.preventDefault();
			submit(e);
		}
	}

	function composerKeyDown(e) {
		// Per UI Events, the keystroke that commits an IME conversion candidate
		// fires keydown with key=="Enter" and isComposing==true (keyCode 229 in
		// Chromium) BEFORE compositionend. Without this guard that Enter would
		// preventDefault the commit and send the half-composed draft. Mirrors
		// the type-anywhere handler's isComposing check above. This guard MUST
		// stay first.
		if (e.isComposing || e.keyCode === 229) return;
		if (e.key === "Escape" && replyTo && !fmtOpen) {
			e.preventDefault();
			setReplyFor(activeDraftKey, null);
			return;
		}
		if (handleFormatShortcut(e)) return;
		if (handleFormatPanelToggle(e)) return;
		if (handleHistoryNav(e)) return;
		if (handleTabComplete(e)) return;
		handleComposerEnter(e);
	}

	const header = topNote(msgs, list.length, () => onLoadOlder({ upstream: true }));

	return (
		<>
			<VirtualList
				key={(buf?.key ?? "") + ":" + (tailNav || 0)}
				items={shown}
				estimate={rowEstimate}
				header={header}
				focusId={focusId}
				layoutKey={layoutKey}
				onNearTop={nearTop}
				onPinned={(p) => {
					pinned.current = p;
					if (!p) return;
					// Reaching the bottom of a buffer showing a non-tail
					// window (paged back past the trim point, or a search
					// jump) reloads the live tail — otherwise live events,
					// which are suppressed while atTail is false, would never
					// reappear until a manual re-select.
					if (msgs?.atTail === false) onReloadTail?.();
					else markRead();
				}}
				renderItem={(ev, i) => (
					<Row ev={ev} selfNick={selfNick} colorOf={colorOf} focused={ev.id === focusId} isHighlight={isHighlight} onRedact={onRedact} canModerate={canModerate} onNick={onNick} onToggle={toggleRun} nicks={nickHi} userhosts={userhosts} statusHost={statusHost} memberPrefixes={nickPrefixes ? memberPrefixes : null} timeFmt={timeFmt} nickSep={nickSep} previews={previews} reply={replyCtl} />
				)}
			/>
			<div class="composer">
				{typers?.length > 0 && (
					<div class="typing-bubble">
						<span class="typing-dots">
							<span /><span /><span />
						</span>
						<span class="typing-label">{typingText(typers)}</span>
					</div>
				)}
				{error && <div class="cmd-error">{error}</div>}
				{replyTo && (
					<div class="reply-chip">
						<span class="reply-chip-text">Replying to <b>{replyTo.nick}</b>{replyExcerpt ? ": " + replyExcerpt : ""}</span>
						<button type="button" class="reply-chip-x" title="Cancel reply (Esc)" onClick={() => setReplyFor(activeDraftKey, null)}>✕</button>
					</div>
				)}
				<form class="compose-box" onSubmit={submit}>
					<span class="prompt">{selfNick || "…"} ›</span>
					<textarea
						ref={taRef}
						class="compose-input"
						rows={draft.includes("\n") ? Math.min(draft.split("\n").length, 8) : 1}
						value={draft}
						onInput={(e) => draftChanged(e.currentTarget.value)}
						onKeyDown={composerKeyDown}
						placeholder={composerPlaceholder(connected, buf?.buffer)}
						disabled={!connected}
					/>
					<FormatPanel
						open={fmtOpen}
						onToggle={() => setFmtOpen((o) => !o)}
						onClose={() => setFmtOpen(false)}
						onApply={applyFmt}
					/>
					<button class="btn-accent" type="submit" disabled={!connected}>Send</button>
				</form>
			</div>
		</>
	);
}
