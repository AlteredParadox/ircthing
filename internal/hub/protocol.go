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

package hub

import (
	"encoding/json"
	"time"
)

// Client sync protocol (browser <-> server WebSocket): JSON messages in a
// versioned envelope.
//
// Forward-compatibility rules (CLAUDE.md):
//   - Unknown message types MUST be ignored, not errored, on both ends.
//   - Envelopes with an unknown version are ignored.
//   - Read markers and history paging are first-class message types from
//     day one so Phase 2 extends the protocol rather than breaking it.
//
// Server -> client types: "event", "state", "history", "read_marker",
// "ok", "error".
// Client -> server types: "send", "get_history", "get_read_marker",
// "set_read_marker".
//
// Seq is a client-chosen request id; responses (and errors) echo it.
// Server pushes (events, state, foreign read-marker updates) carry no Seq.

const ProtocolVersion = 1

type Envelope struct {
	V    int             `json:"v"`
	Type string          `json:"type"`
	Seq  int64           `json:"seq,omitempty"`
	Data json.RawMessage `json:"data,omitempty"`
}

// EventData is one message in a buffer — both live pushes ("event") and
// the elements of a history page. Times are unix milliseconds everywhere
// in the protocol.
type EventData struct {
	Network      string `json:"network"`
	Buffer       string `json:"buffer"`
	ID           int64  `json:"id"`
	Time         int64  `json:"time"`
	MsgID        string `json:"msgid,omitempty"`
	Sender       string `json:"sender"`
	Command      string `json:"command"`
	Raw          string `json:"raw"`
	Redacted     bool   `json:"redacted,omitempty"`
	RedactReason string `json:"redact_reason,omitempty"`
	// Private marks a message that was sent to us privately but is filed in
	// a channel buffer (+channel-context).
	Private bool `json:"private,omitempty"`
	// Reactions on this message (history pages only; live changes arrive
	// as "reaction" pushes).
	Reactions []ReactionData `json:"reactions,omitempty"`
}

// ReactionData is one distinct reaction on a message and the nicks that
// gave it, in the order they did.
type ReactionData struct {
	Reaction string   `json:"reaction"`
	Nicks    []string `json:"nicks"`
}

// ReactReq adds or (Remove) withdraws our reaction to a message ("react";
// +draft/react / +draft/unreact with +reply naming the message). Acked with
// "ok"; the change itself arrives as a "reaction" push like anyone else's.
type ReactReq struct {
	Network  string `json:"network"`
	Buffer   string `json:"buffer"`
	MsgID    string `json:"msgid"`
	Reaction string `json:"reaction"`
	Remove   bool   `json:"remove,omitempty"`
}

// ReactionPush is the "reaction" push: Nick added (or Removed) Reaction on
// the message with MsgID in a buffer.
type ReactionPush struct {
	Network  string `json:"network"`
	Buffer   string `json:"buffer"`
	MsgID    string `json:"msgid"`
	Nick     string `json:"nick"`
	Reaction string `json:"reaction"`
	Removed  bool   `json:"removed,omitempty"`
	// Casemapping is how the network compares nicks (see NetworkInfo). It
	// rides on every push so that the browser applies THIS change with the
	// right mapping even before — or between — buffer-list snapshots: a
	// push folded with a guessed mapping can remove the wrong person, and
	// nothing puts them back.
	Casemapping string `json:"casemapping,omitempty"`
}

// MonitorEntry is one monitored nick and its last-known presence.
type MonitorEntry struct {
	Nick   string `json:"nick"`
	Online bool   `json:"online"`
}

// MonitorReq names a network and nick for monitor_add / monitor_remove.
type MonitorReq struct {
	Network string `json:"network"`
	Nick    string `json:"nick"`
}

// MonitorsData answers "get_monitors": the buddy list for a network.
type MonitorsData struct {
	Network  string         `json:"network"`
	Monitors []MonitorEntry `json:"monitors"`
}

// PresenceData announces a monitored nick's online/offline change
// ("presence").
type PresenceData struct {
	Network string `json:"network"`
	Nick    string `json:"nick"`
	Online  bool   `json:"online"`
}

// RedactReq asks to delete one of our messages ("redact",
// draft/message-redaction). The server decides whether it is allowed.
type RedactReq struct {
	Network string `json:"network"`
	Buffer  string `json:"buffer"`
	MsgID   string `json:"msgid"`
	Reason  string `json:"reason,omitempty"`
}

// RedactData announces a message was redacted ("redact"): the client
// tombstones the message with that msgid in the buffer.
type RedactData struct {
	Network string `json:"network"`
	Buffer  string `json:"buffer"`
	MsgID   string `json:"msgid"`
	By      string `json:"by,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// StateData reports a network connection state change ("state").
type StateData struct {
	Network string `json:"network"`
	State   string `json:"state"`
	Error   string `json:"error,omitempty"`
	// Nick is set when the push announces our own nick changing (see
	// announceOwnNick); State then repeats the current connection state.
	Nick string `json:"nick,omitempty"`
}

// Cursor is a history position, matching store.Cursor.
type Cursor struct {
	TS int64 `json:"ts"`
	ID int64 `json:"id"`
}

// HistoryReq asks for a page of history ("get_history"). At most one
// anchor may be set; none means "the newest page". Around returns a page
// centered on (and including) the cursor, for jumping to a search hit.
// Limit is clamped server-side.
type HistoryReq struct {
	Network     string  `json:"network"`
	Buffer      string  `json:"buffer"`
	Before      *Cursor `json:"before,omitempty"`
	After       *Cursor `json:"after,omitempty"`
	Around      *Cursor `json:"around,omitempty"`
	BeforeMsgID string  `json:"before_msgid,omitempty"`
	// AroundMsgID centers the page on a message known only by its msgid —
	// jumping to the parent of a reply that is not loaded.
	AroundMsgID string `json:"around_msgid,omitempty"`
	AfterMsgID  string `json:"after_msgid,omitempty"`
	Limit       int    `json:"limit,omitempty"`
}

// SearchReq is a full-text search ("search"). Network (then Buffer)
// narrow the scope; both empty searches everything. Before paginates to
// older matches.
type SearchReq struct {
	Network string  `json:"network,omitempty"`
	Buffer  string  `json:"buffer,omitempty"`
	Query   string  `json:"query"`
	Before  *Cursor `json:"before,omitempty"`
	Limit   int     `json:"limit,omitempty"`
}

// SearchData is the "search_results" response: matching messages, newest
// first, each carrying its own network/buffer (results span buffers).
type SearchData struct {
	Query    string      `json:"query"`
	Messages []EventData `json:"messages"`
	HasMore  bool        `json:"has_more"`
}

// HistoryData is the "history" response: messages in ascending time order.
type HistoryData struct {
	Network  string      `json:"network"`
	Buffer   string      `json:"buffer"`
	Messages []EventData `json:"messages"`
	// HasMore reports that additional messages exist beyond this response in
	// the direction requested. A page may be shorter than the requested count
	// when the encoded-byte limit, rather than the count limit, was reached.
	HasMore bool `json:"has_more"`
	// UpstreamMore is set on a page that ends the LOCAL history going back
	// (HasMore false) when the IRC server may hold older messages still —
	// the client then offers "load older history from the server"
	// ("fetch_older"). UpstreamPending reports such a fetch already in flight.
	UpstreamMore    bool `json:"upstream_more,omitempty"`
	UpstreamPending bool `json:"upstream_pending,omitempty"`
}

// FetchOlderReq asks the hub to fetch, from the IRC server, the page of
// history older than everything stored for a buffer ("fetch_older";
// CHATHISTORY BEFORE). Acked with "ok"; the outcome follows as a
// "history_older" push.
type FetchOlderReq struct {
	Network string `json:"network"`
	Buffer  string `json:"buffer"`
}

// HistoryOlderData is the "history_older" push: a fetch_older finished.
// Count older messages were stored (strictly older than anything the client
// has loaded, so no page is invalidated — the client just pages back
// again); More says whether asking once more can yield anything.
type HistoryOlderData struct {
	Network string `json:"network"`
	Buffer  string `json:"buffer"`
	Count   int    `json:"count"`
	More    bool   `json:"more"`
}

// MarkerRef names a buffer's read marker ("get_read_marker").
type MarkerRef struct {
	Network string `json:"network"`
	Buffer  string `json:"buffer"`
}

// SetMarkerData advances a read marker ("set_read_marker").
type SetMarkerData struct {
	Network string `json:"network"`
	Buffer  string `json:"buffer"`
	Time    int64  `json:"time"`
}

// MarkerData is the "read_marker" response and cross-device push. The
// value is authoritative: it may be newer than what a set requested,
// because markers never move backwards. 0 means unset.
type MarkerData struct {
	Network string `json:"network"`
	Buffer  string `json:"buffer"`
	Time    int64  `json:"time"`
}

// NetworkInfo describes one configured network connection ("buffers").
type NetworkInfo struct {
	Name      string `json:"name"`
	State     string `json:"state"`
	Nick      string `json:"nick"`
	ChanTypes string `json:"chantypes,omitempty"` // ISUPPORT CHANTYPES
	// Casemapping is how this network compares nicks ("ascii", "rfc1459" or
	// "rfc1459-strict"), for the browser's own comparisons — who gave a
	// reaction, say. Empty means the rfc1459 default.
	Casemapping string `json:"casemapping,omitempty"`
	// AccountExtban is the ban-mask prefix that matches a services account
	// on this network ("$R:", "~account:"); the client appends the account
	// name to offer "ban account". Empty when the server advertises none.
	AccountExtban string `json:"account_extban,omitempty"`
	// Icon is the network's icon URL (ISUPPORT draft/ICON, {size} filled
	// in). The browser never fetches it directly: it goes through the
	// thumbnail proxy like any other remote image.
	Icon string `json:"icon,omitempty"`
	// Registration is set when the connection can register an account
	// (draft/account-registration is enabled), with what the server says
	// about it. Nil otherwise.
	Registration *RegistrationInfo `json:"registration,omitempty"`
}

// RegistrationInfo is what a network's draft/account-registration
// capability value says about registering an account.
type RegistrationInfo struct {
	CustomName    bool `json:"custom_name,omitempty"`    // the account may be named other than our nick
	EmailRequired bool `json:"email_required,omitempty"` // an email address is needed
	MinPassword   int  `json:"min_password,omitempty"`   // bytes; 0 = not stated
	MaxPassword   int  `json:"max_password,omitempty"`
}

// RegisterAccountReq asks the network to register an account
// ("register_account"; REGISTER). Account "" means our current nick, Email
// "" none. Acked with "ok" once sent; the outcome arrives as an
// "account_registration" push.
type RegisterAccountReq struct {
	Network  string `json:"network"`
	Account  string `json:"account,omitempty"`
	Email    string `json:"email,omitempty"`
	Password string `json:"password"`
}

// VerifyAccountReq completes a registration that needs a code
// ("verify_account"; VERIFY).
type VerifyAccountReq struct {
	Network string `json:"network"`
	Account string `json:"account,omitempty"`
	Code    string `json:"code"`
}

// AccountRegistrationData is the "account_registration" push: the server's
// answer to a REGISTER or VERIFY. Result is "success",
// "verification_required" or "failed" (then Code is the FAIL code).
type AccountRegistrationData struct {
	Network string `json:"network"`
	Step    string `json:"step"` // "register" | "verify"
	Result  string `json:"result"`
	Code    string `json:"code,omitempty"`
	Account string `json:"account,omitempty"`
	Message string `json:"message,omitempty"`
}

// BufferInfo describes one buffer for the sidebar ("buffers").
type BufferInfo struct {
	Network  string `json:"network"`
	Buffer   string `json:"buffer"`
	LastTime int64  `json:"last_time"` // unix ms of newest message, 0 if none
	Marker   int64  `json:"marker"`    // unix ms read marker, 0 if unset
	Unread   int64  `json:"unread"`    // messages newer than the marker
}

// BuffersData answers "get_buffers" (which carries no request data): the
// initial state a client needs to draw its sidebar.
type BuffersData struct {
	Networks []NetworkInfo `json:"networks"`
	Buffers  []BufferInfo  `json:"buffers"`
	// Truncated is explicit because silently omitting buffers can otherwise
	// look like data loss. The response favors the most recently active rows.
	Truncated bool `json:"truncated"`
}

// SendData submits an outgoing message ("send"). Newlines split it into
// one PRIVMSG per line.
type SendData struct {
	Network string `json:"network"`
	Target  string `json:"target"`
	Text    string `json:"text"`
	// ReplyTo is the msgid of the message this one answers (+reply client
	// tag). Dropped silently where the server offers no message-tags or
	// blocks the tag; the message is then sent as an ordinary one.
	ReplyTo string `json:"reply_to,omitempty"`
}

// CommandData submits a structured IRC command ("command"). The server
// accepts only an allowlist (JOIN, PART, NICK, TOPIC) and validates
// params; everything else is rejected rather than passed through.
type CommandData struct {
	Network string   `json:"network"`
	Command string   `json:"command"`
	Params  []string `json:"params"`
}

// ChannelReq asks for a channel's live state ("get_channel").
type ChannelReq struct {
	Network string `json:"network"`
	Buffer  string `json:"buffer"`
	// After is an optional paging cursor: the MembersAfter value of the
	// previous page's response. Absent/empty requests the first page, so
	// clients unaware of cursors get exactly the pre-cursor behavior
	// (envelope forward-compat: unknown/absent field, old semantics).
	After string `json:"after,omitempty"`
}

// MemberData is one channel occupant.
type MemberData struct {
	Nick    string `json:"nick"`
	Prefix  string `json:"prefix,omitempty"`  // status prefixes, highest first ("@+")
	Away    bool   `json:"away,omitempty"`    // WHOX on join + away-notify
	Account string `json:"account,omitempty"` // services account, "" if logged out/unknown
	Bot     bool   `json:"bot,omitempty"`     // bot mode (ISUPPORT BOT letter in WHOX flags)
	User    string `json:"user,omitempty"`    // ident, from userhost-in-names / JOIN / CHGHOST
	Host    string `json:"host,omitempty"`    // hostname, same sources
	// DisplayName and Avatar come from draft/metadata-2. Avatar is an image
	// URL ({size} filled in); the browser never fetches it directly — it
	// goes through the thumbnail proxy like any other remote image.
	DisplayName string `json:"display_name,omitempty"`
	Avatar      string `json:"avatar,omitempty"`
}

// ChannelData answers "get_channel": topic and membership as currently
// known. Joined is false for channels we are not in (PM buffers,
// disconnected networks) — members and topic are then empty.
type ChannelData struct {
	Network string       `json:"network"`
	Buffer  string       `json:"buffer"`
	Joined  bool         `json:"joined"`
	Topic   string       `json:"topic"`
	Members []MemberData `json:"members"`
	// Truncated reports that the roster snapshot was bounded for transport —
	// for cursor-aware clients it means "more pages exist": request again
	// with After = MembersAfter to continue.
	Truncated bool `json:"truncated"`
	// MembersAfter is the cursor for the next page, set when Truncated and
	// the connection supports paging (the folded key of the last member in
	// this response — so a byte-capped page simply yields an earlier
	// cursor). Empty with Truncated set means no continuation is available.
	MembersAfter string `json:"members_after,omitempty"`
}

// MembersChangedData is a server push hinting that channel state changed
// and interested clients should refetch ("members_changed"). An empty
// Buffer means anywhere on the network (QUIT/NICK span channels).
type MembersChangedData struct {
	Network string `json:"network"`
	Buffer  string `json:"buffer"`
}

// HistoryChangedData announces that stored history for a buffer changed
// outside the live event flow (chathistory backfill); clients should
// drop cached pages for the buffer and refetch ("history_changed").
type HistoryChangedData struct {
	Network string `json:"network"`
	Buffer  string `json:"buffer"`
}

// TypingData carries draft/typing state ("typing", both directions).
// Client -> server it sets our state for a buffer (Nick ignored, Seq may
// be 0 for fire-and-forget); server -> client it reports someone else's.
// Typing is ephemeral: never persisted, cleared by expiry or a message.
type TypingData struct {
	Network string `json:"network"`
	Buffer  string `json:"buffer"`
	Nick    string `json:"nick,omitempty"`
	State   string `json:"state"` // "active", "paused" or "done"
}

// ServerInfoData is an ephemeral informational line ("server_info"):
// command replies (WHOIS, LIST, AWAY, ...) and error numerics. Clients
// render it in the active buffer; it is never persisted.
type ServerInfoData struct {
	Network string `json:"network"`
	Text    string `json:"text"`
}

// WhoisData is one accumulated WHOIS reply ("whois"), rendered as a card
// in the target nick's query buffer. Fields are omitted when the server
// did not report them.
type WhoisData struct {
	Network  string `json:"network"`
	Nick     string `json:"nick"`
	User     string `json:"user,omitempty"`
	Host     string `json:"host,omitempty"`
	Realname string `json:"realname,omitempty"`
	Account  string `json:"account,omitempty"`
	Server   string `json:"server,omitempty"`
	Channels string `json:"channels,omitempty"`
	Away     string `json:"away,omitempty"`
	Actual   string `json:"actual,omitempty"` // real host/IP (338/378)
	Idle     int64  `json:"idle,omitempty"`   // seconds
	Signon   int64  `json:"signon,omitempty"` // unix seconds
	Secure   bool   `json:"secure,omitempty"`
	Bot      bool   `json:"bot,omitempty"`
	Operator bool   `json:"operator,omitempty"`
	// Info holds the reply's free-text lines (276 certificate fingerprint,
	// 320 "special", 379 user modes), shown verbatim.
	Info []string `json:"info,omitempty"`

	// whowas marks a placeholder for a WHOWAS entry in progress (not a
	// card); opened is when the accumulation began (see whoisTimeout).
	whowas bool
	opened time.Time
}

// PrefsData carries the client preferences blob ("prefs" pushes and
// responses, and the "set_prefs" request). The server stores it opaquely
// (clients validate their own settings shape); it exists server-side so
// appearance follows the user across devices. Null/absent means nothing
// stored yet.
type PrefsData struct {
	Prefs json.RawMessage `json:"prefs,omitempty"`
}

// RulesData carries the synced highlight-keyword rules ("rules" pushes
// and responses, and the "set_rules" request). Unlike the opaque prefs
// blob, the server PARSES these: the Web Push pusher evaluates the same
// rules the browsers do, so all devices — connected or asleep — agree on
// what highlights. An absent/empty list means mentions-only.
// Seeded (responses/broadcasts only; ignored on set_rules) reports that
// a rules blob EXISTS server-side, distinguishing "never stored" from
// "user deleted every rule": the client seeds from its localStorage
// cache only in the never-stored case — otherwise a device with a stale
// cache would resurrect deliberately-deleted rules.
type RulesData struct {
	Rules  []Rule `json:"rules"`
	Seeded bool   `json:"seeded,omitempty"`
}

// FiltersData carries the synced ignore and mute lists ("filters"
// pushes/responses and the "set_filters" request). Parsed like rules,
// for the same reason: the Web Push pusher must not notify for an
// ignored sender or a muted buffer. Ignores map network -> lowercased
// nicks (the client's ASCII fold — deliberately not the server's
// casemapping, mirroring web/src/local.js isIgnored); mutes are buffer
// keys in the client's network+"\n"+buffer form.
// NetworkRenameData announces a network rename ("network_renamed"
// broadcast) so clients rewrite their LOCAL copies of the synced,
// name-referencing lists (rule scopes, ignores, mutes) — including
// dirty copies whose eventual re-push must not carry the old name back.
type NetworkRenameData struct {
	Old string `json:"old"`
	New string `json:"new"`
}

// Seeded: same semantics as RulesData.Seeded.
type FiltersData struct {
	Ignores map[string][]string `json:"ignores"`
	Mutes   []string            `json:"mutes"`
	Seeded  bool                `json:"seeded,omitempty"`
}

// ErrorData is the "error" response.
type ErrorData struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// envelope marshals a payload into a versioned envelope. Payloads are our
// own types; marshaling them cannot fail.
func envelope(typ string, seq int64, data any) Envelope {
	var raw json.RawMessage
	if data != nil {
		raw, _ = json.Marshal(data)
	}
	return Envelope{V: ProtocolVersion, Type: typ, Seq: seq, Data: raw}
}

func errEnvelope(seq int64, code, msg string) Envelope {
	return envelope("error", seq, ErrorData{Code: code, Message: msg})
}

// ---- network management (get_networks / put_network / delete_network,
// join_channel / part_channel) ----

// NetworkConfigData is one stored network definition plus its live
// connection state ("" when not running).
type NetworkConfigData struct {
	Name        string          `json:"name"`
	State       string          `json:"state,omitempty"`
	Config      json.RawMessage `json:"config,omitempty"`
	Oversized   bool            `json:"oversized,omitempty"`
	Invalid     bool            `json:"invalid,omitempty"`
	InvalidName bool            `json:"invalid_name,omitempty"`
	RecoveryID  int64           `json:"recovery_id,omitempty"`
}

// GetNetworksReq pages definitions by an opaque store cursor. Zero starts at
// the beginning.
type GetNetworksReq struct {
	After int64 `json:"after,omitempty"`
}

// GetNetworkReq fetches exactly one definition for the edit form. Keeping this
// separate from the recovery listing makes editability independent of page
// count and concurrent insertions.
type GetNetworkReq struct {
	Network string `json:"network"`
}

// NetworksData answers "get_networks". Pages are explicit so a large set of
// definitions can never exceed the WebSocket queue's single-frame budget.
type NetworksData struct {
	Networks []NetworkConfigData `json:"networks"`
	HasMore  bool                `json:"has_more"`
	Next     int64               `json:"next,omitempty"`
}

type NetworkData struct {
	Network NetworkConfigData `json:"network"`
}

// PutNetworkReq adds or edits a network. OldName identifies the
// definition being edited (empty = add); a differing effective name in
// Config renames, carrying the stored history along.
type PutNetworkReq struct {
	OldName string          `json:"old_name,omitempty"`
	Config  json.RawMessage `json:"config"`
}

// NetworkRef names a network ("delete_network" request,
// "network_removed" push).
type NetworkRef struct {
	Network string `json:"network"`
}

// ChannelRef names a channel on a network ("join_channel" /
// "part_channel").
type ChannelRef struct {
	Network string `json:"network"`
	Channel string `json:"channel"`
}

// BufferRef names a buffer ("close_buffer" request, "buffer_closed"
// push). Purge on a close_buffer request: missing or true deletes the
// buffer's stored history (the original, destructive behavior — older
// clients keep it); false archives instead — hidden from get_buffers with
// history intact, resurfacing on new conversation. In the ok response and
// the buffer_closed push the handler sets Purge to the RESOLVED boolean
// (always present from this version on), so clients can tell a
// destructive purge from an archive; absent there means an older server.
type BufferRef struct {
	Network string `json:"network"`
	Buffer  string `json:"buffer"`
	Purge   *bool  `json:"purge,omitempty"`
}
