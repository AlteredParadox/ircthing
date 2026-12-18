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

package irc

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	ircv4 "gopkg.in/irc.v4"

	"ircthing/internal/wgdial"
)

// State of a network connection, reported via Event.
type State int

const (
	StateDisconnected State = iota
	StateConnecting
	StateRegistered
)

func (s State) String() string {
	switch s {
	case StateDisconnected:
		return "disconnected"
	case StateConnecting:
		return "connecting"
	case StateRegistered:
		return "registered"
	default:
		return fmt.Sprintf("State(%d)", int(s))
	}
}

type EventKind int

const (
	EventState EventKind = iota
	EventMessage
)

// Event is what a Manager reports to its consumer (the hub).
type Event struct {
	Network string
	Kind    EventKind
	// Msg is set for EventMessage: one server message, including those
	// received during registration.
	Msg *ircv4.Message
	// Affected lists the channels a live QUIT/NICK touches — the
	// sender's shared channels, captured before the roster processed the
	// message and forgot them. Empty for every other message.
	Affected []string
	// State is set for EventState; Err carries the disconnect reason when
	// State is StateDisconnected.
	State State
	Err   error
	Time  time.Time
	// Gen is the connection generation this event belongs to (see monGen). A
	// consumer acting on connection-scoped state (e.g. a MONITOR 734) uses it
	// to ignore a numeric that was buffered from a now-superseded connection.
	Gen uint64
}

var (
	ErrNotConnected  = errors.New("irc: not connected")
	ErrSendQueueFull = errors.New("irc: send queue full")
)

// Manager maintains one IRC network connection: it dials (TLS unless
// plaintext is explicitly allowed), registers with optional SASL PLAIN,
// answers PING, detects dead connections with its own keepalive PING, and
// reconnects with exponential backoff + jitter. Per the concurrency model
// there is one read loop and one flood-limited writer goroutine per
// connection; Run itself is the read loop.
type Manager struct {
	cfg    Config
	events chan Event
	out    chan *ircv4.Message
	sendMu sync.Mutex // lifecycle lock: enqueue vs registered/drain
	// reauth is the in-flight post-registration SASL exchange, lastReauth
	// when the last one started, and liveSecure whether the current
	// connection runs over TLS (see reauth.go). Read-loop only.
	reauth     *saslReauth
	lastReauth time.Time
	liveSecure bool
	// saslRequested: we sent a post-registration CAP REQ :sasl whose ACK is
	// outstanding. reauthDeferred: a CAP NEW :sasl arrived inside the
	// re-auth interval and is still to be answered. Read-loop only.
	saslRequested  bool
	reauthDeferred bool

	// pendingCapVals holds values from post-registration CAP NEW,
	// published into capVals when the capability is ACKed. Read-loop
	// only.
	pendingCapVals map[string]string
	registered     atomic.Bool
	nick           atomic.Value // string: current nick once registered
	// ownMask is the user@host of our own hostmask as the server shows it
	// to others (ownIdent), learned from our self-prefixed lines, CHGHOST
	// and 396; zero until then. Written by the read loop, read by sendAll
	// on the hub goroutine (see ownPrefixLen).
	ownMask atomic.Value // ownIdent
	caps    atomic.Value // map[string]bool, copy-on-write: enabled capabilities
	capVals atomic.Value // map[string]string: values of enabled caps
	isup    *isupport
	roster  *roster
	// joined is the rejoin set: channels to (re)join on every
	// registration (the configured ones plus runtime JOINs, minus runtime
	// PARTs — a KICK deliberately does not remove the intent; bouncers
	// rejoin), each with its channel key ("" for none) so a +k channel
	// comes back too. Keyed by the channel's raw spelling, NOT a folded
	// name: the server's CASEMAPPING is unknown at construction (005
	// arrives only in the read loop), so folding here would wrongly merge
	// distinct channels like #[x] and #{x} on an ascii-casemapping server.
	// Only the run goroutine touches it.
	joined map[string]string // raw channel -> key ("" = none)

	// keysMu guards joinKeys: FOLDED channel -> the key of our most recent
	// outgoing JOIN for it this connection ("" when that JOIN carried
	// none). Recorded by sendAll (hub goroutine) — the key is only ever on
	// the wire in OUR command, never in the server's echo — and consumed
	// by the self-JOIN echo (rememberJoinIntent, read loop) to stamp the
	// rejoin set; the hub reads it via ChannelKey to persist the key.
	// Cleared by our self-PART and reset per connection.
	keysMu   sync.Mutex
	joinKeys map[string]string

	// namesMu guards namesReq: channels for which we have already sent an
	// explicit NAMES this connection (no-implicit-names). Touched by
	// EnsureNames (hub goroutine) and reset on reconnect (run goroutine).
	// namesGen bumps on every resetNames so a NAMES send that straddles a
	// reconnect cannot stamp its request into the fresh connection's map.
	namesMu sync.Mutex
	// away is our own away status on the current connection (preaway.go).
	away awayTracker
	// secure is whether the current connection runs over TLS (the real
	// transport, as the handshake sees it — not the configured intent).
	secure atomic.Bool
	// connGen numbers the connection attempts (ConnGeneration);
	// lastSecretGen is the generation SendSecret last queued on.
	connGen       atomic.Uint64
	lastSecretGen atomic.Uint64
	// metaSyncs are postponed METADATA SYNC requests (metadata.go); owned by
	// the connection goroutine, reset per connection.
	metaSyncs map[string]*metaSync
	// metaJoinTokens/metaJoinAt are the budget for syncing the metadata of
	// users who join (see joinSync); connection goroutine only.
	metaJoinTokens int
	metaJoinAt     time.Time
	// metaSubscribed: METADATA SUB has been sent on this connection.
	metaSubscribed bool
	namesReq       map[string]bool
	namesGen       uint64

	// whoxDone tracks channels already WHOX-queried this connection (see
	// maybeWHOX). Only the read loop touches it.
	whoxDone map[string]bool

	// monActive maps FOLDED nick -> wire spelling for the nicks currently
	// MONITORed on THIS connection (the server's own list). ReconcileMonitored
	// diffs the desired list against it; the wire spelling is kept so a removal
	// sends the exact form that was added. monLimit734 records a capacity a 734
	// revealed (0 = only the ISUPPORT limit applies).
	//
	// A delayed 734 makes an incremental update ambiguous: the rejected nick may
	// have been removed and successfully re-added since the server generated the
	// numeric. monRebuildPending therefore forces the next reconcile to clear and
	// rebuild the whole server list. After a successful rebuild,
	// monRecovered734/monRecoveredCap suppress stale same-or-higher-cap 734s;
	// only a genuinely tighter cap can trigger another rebuild. All fields reset
	// per connection and are guarded by monActiveMu; mutations arrive from the
	// hub goroutine, the reset from the run loop.
	monActiveMu       sync.Mutex
	monActive         map[string]string
	monLimit734       int
	monRebuildPending bool
	monRecovered734   bool
	monRecoveredCap   int
	// monGen is the connection generation, bumped at the start of every
	// connection (runOnce). emit stamps it onto each event so a delayed
	// MONITOR 734 buffered from an old connection can be ignored rather than
	// installing its limit into the current connection's state.
	monGen atomic.Uint64

	// stsMu guards the active STS policy (sts.go): connect to stsPort
	// with TLS until stsUntil (zero stsUntil with a port = session-only
	// upgrade). stsLastDur is the most recently advertised duration, used
	// to reschedule the expiry when a connection closes.
	stsMu      sync.Mutex
	stsPort    int
	stsUntil   time.Time
	stsLastDur time.Duration
	// stsRevision is the persistent hostname-policy generation loaded/written
	// by this manager. stsRevisionKnown says whether it is safe to use as a CAS
	// base.
	stsRevision      uint64
	stsRevisionKnown bool
	// stsPolicyEpoch is the semantic policy generation. Unlike stsRevision it
	// does not change for disconnect-time expiry reschedules, so a successful
	// reschedule by another profile cannot make us discard a newer verified
	// policy whose full persistence failed.
	stsPolicyEpoch      uint64
	stsPolicyEpochKnown bool
	stsSession          bool // insecure CAP LS upgrade not yet backed by persistence
	// stsDirty retains an active policy learned on a verified TLS connection (or
	// its disconnect-time expiry extension) when persistence fails. Reloads
	// merge it with the store until a different shared policy epoch proves that
	// another manager published a newer authoritative policy.
	stsDirty bool
	// stsDirtyFull is set when publishing a newly advertised policy failed.
	// Disconnect-time rescheduling cannot repair that with an expiry-only CAS
	// (the port/duration may also have changed), so it retains the local policy
	// until a future secure advertisement retries the full write.
	stsDirtyFull           bool
	stsDirtyBaseEpoch      uint64
	stsDirtyBaseEpochKnown bool

	batchSeq atomic.Uint64 // outgoing multiline batch reference counter

	// dropMu guards the aggregated CHATHISTORY-drop warning state (see
	// noteHistoryDrop); RequestChatHistory is called from the hub goroutine.
	dropMu    sync.Mutex
	dropCount int
	dropLogAt time.Time

	// wgTun publishes the lazily-built WireGuard egress tunnel. Only the Run
	// goroutine builds/re-resolves it and wgClose swaps it away, while media
	// request goroutines only Load it. Keeping the long endpoint resolution and
	// tunnel build outside a mutex means a canceled HTTP request can never hang
	// behind that work merely to discover that the tunnel is not ready yet.
	wgTun atomic.Pointer[wgdial.Tunnel]
}

// Name returns the configured network label.
func (m *Manager) Name() string { return m.cfg.Name }

// Nick returns the nick the server currently knows us by: empty before
// the first registration, then kept current across nick changes and
// reconnects.
func (m *Manager) Nick() string {
	n, _ := m.nick.Load().(string)
	return n
}

func NewManager(cfg Config) (*Manager, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	cfg.applyDefaults()
	isup := newISupport()
	m := &Manager{
		cfg:    cfg,
		events: make(chan Event, 256),
		// out buffers the normal-priority send queue. It must hold a whole
		// reconnect's registration fan-out (per-query CHATHISTORY + MARKREAD,
		// MONITOR, per-channel backfills) because the writer serves the higher-
		// priority `internal` rejoin-JOIN queue first, starving `out` for the
		// ~tens of seconds the paced JOINs take — so the fan-out cannot drain
		// until then and must be buffered. 512 covers the documented 5-network/
		// 50-channel scale with headroom (was 64, which a heavy account could
		// overrun, silently dropping the tail — see the discard note in the hub's
		// backfill/MONITOR path; the complete fix is a bounded off-goroutine
		// retry, tracked as a follow-up).
		out:            make(chan *ircv4.Message, 512),
		isup:           isup,
		roster:         newRoster(isup),
		joined:         make(map[string]string),
		joinKeys:       make(map[string]string),
		namesReq:       make(map[string]bool),
		whoxDone:       make(map[string]bool),
		monActive:      make(map[string]string),
		pendingCapVals: make(map[string]string),
	}
	for _, ch := range cfg.Channels {
		m.joined[ch] = cfg.ChannelKeys[ch] // raw key; see the joined field comment
	}
	return m, nil
}

// IsChannel reports whether target names a channel per the server's
// ISUPPORT CHANTYPES.
func (m *Manager) IsChannel(target string) bool {
	return m.isup.IsChannel(target)
}

// ChanTypes returns the server's channel prefix characters.
// Fold lowercases a name per the connection's ISUPPORT CASEMAPPING.
func (m *Manager) Fold(name string) string { return m.isup.Fold(name) }

// defaultLineLen is the RFC 1459 line limit (message + CRLF) used until a
// server advertises ISUPPORT LINELEN, and always during registration.
const defaultLineLen = 512

// lineLen returns the server's advertised LINELEN, floored at the RFC 1459
// default. A server may legitimately RAISE the limit, but must never lower
// the effective OUTBOUND limit below 512: this value gates the writer's
// FATAL length backstop and boundedPong's budget, so a hostile 005
// LINELEN=1 would otherwise reject even a mandatory PONG and pin the network
// in a tight, backoff-reset reconnect loop. Mirrors the reader's clamp in
// linereader.setLimit.
func (m *Manager) lineLen() int {
	if v, ok := m.isup.Raw("LINELEN"); ok {
		if n, _ := strconv.Atoi(v); n > defaultLineLen {
			return n
		}
	}
	return defaultLineLen
}

// checkLineLen rejects a message whose serialized form (tags excluded —
// message tags have their own separate budget per the IRCv3
// message-tags spec) plus CRLF exceeds the server's line length.
func checkLineLen(msg *ircv4.Message, limit int) error {
	bare := *msg
	bare.Tags = nil
	if n := len(bare.String()) + 2; n > limit {
		return fmt.Errorf("irc: line is %d bytes; the server's limit is %d", n, limit)
	}
	return nil
}

// relayedCommand reports whether the server forwards our msg to other
// users with our own ":nick!user@host " source prefix prepended.
func relayedCommand(cmd string) bool {
	switch cmd {
	case "PRIVMSG", "NOTICE", "TAGMSG":
		return true
	}
	return false
}

// checkRelayedLen is checkLineLen for a line the server relays: the RFC
// 2812 §2.3 limit (512 bytes, or ISUPPORT LINELEN) bounds the line as the
// RECIPIENTS receive it, i.e. including the ":nick!user@host " prefix the
// server prepends — so an outbound PRIVMSG that fits our socket but not
// theirs is silently truncated for every recipient. Budgeting the prefix
// here keeps the "nothing is silently truncated" guarantee end to end.
func checkRelayedLen(msg *ircv4.Message, limit, prefix int) error {
	bare := *msg
	bare.Tags = nil
	if n := len(bare.String()) + 2; n+prefix > limit {
		return fmt.Errorf("irc: line is %d bytes; the server's %d-byte limit leaves %d after the %d-byte nick!user@host prefix it relays", n, limit, limit-prefix, prefix)
	}
	return nil
}

// ownIdent is the user@host half of our own hostmask (see Manager.ownMask).
type ownIdent struct {
	user, host string
}

// Fallback ident/host budget while ownMask is unknown on a connection (no
// self-prefixed line yet — e.g. a DM sent before any JOIN echo) and the
// server advertises no ISUPPORT USERLEN/HOSTLEN: the caps of the
// Solanum/Charybdis family (USERLEN 10 incl. the "~", HOSTLEN 63, one DNS
// label / a typical cloak). Conservative for ident, generous for host.
const (
	fallbackUserLen = 10
	fallbackHostLen = 63
)

// ownPrefixLen returns the byte length of the ":nick!user@host " source
// prefix the server prepends when relaying one of our lines. The nick is
// authoritative (Nick); user/host come from ownMask when learned, else
// from ISUPPORT USERLEN/HOSTLEN (InspIRCd, Ergo), else the fallback caps.
func (m *Manager) ownPrefixLen() int {
	id, _ := m.ownMask.Load().(ownIdent)
	user, host := len(id.user), len(id.host)
	if user == 0 {
		user = m.isupInt("USERLEN", fallbackUserLen)
	}
	if host == 0 {
		host = m.isupInt("HOSTLEN", fallbackHostLen)
	}
	return len(":") + len(m.Nick()) + len("!") + user + len("@") + host + len(" ")
}

// isupInt returns an ISUPPORT parameter as a positive integer, or def when
// it is unadvertised or not a positive number.
func (m *Manager) isupInt(name string, def int) int {
	if v, ok := m.isup.Raw(name); ok {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

// noteOwnIdent learns our user@host from a live line: the prefix of any
// self-originated line the server relays back (the JOIN echo, echo-message
// PRIVMSGs, MODE, TOPIC, ...), a CHGHOST for us (chghost), and 396
// RPL_HOSTHIDDEN ("<nick> <host> :is now your visible host", the classic
// cloak notice; host only). Values are clamped and detached from the line
// buffer (clampRoster) like every other retained server string.
func (m *Manager) noteOwnIdent(in *ircv4.Message) {
	if in.Command == "396" {
		if host := in.Param(1); host != "" && m.isup.FoldEqual(in.Param(0), m.Nick()) {
			cur, _ := m.ownMask.Load().(ownIdent)
			m.ownMask.Store(ownIdent{user: cur.user, host: clampRoster(host)})
		}
		return
	}
	if in.Prefix == nil || in.Prefix.User == "" || in.Prefix.Host == "" || !m.isup.FoldEqual(in.Prefix.Name, m.Nick()) {
		return
	}
	user, host := in.Prefix.User, in.Prefix.Host
	if in.Command == "CHGHOST" && len(in.Params) >= 2 {
		user, host = in.Param(0), in.Param(1)
	}
	m.ownMask.Store(ownIdent{user: clampRoster(user), host: clampRoster(host)})
}

// ErrUnsafeFraming reports a message carrying CR, LF, or NUL — the
// characters that frame IRC lines. Enforced centrally on every outbound
// message so a client-supplied parameter can never inject extra protocol
// lines, independent of any handler-level checks.
var ErrUnsafeFraming = errors.New("irc: message contains CR, LF, or NUL")

func hasFramingBytes(s string) bool {
	return strings.ContainsAny(s, "\r\n\x00")
}

// framingStripper removes the bytes that frame IRC lines. Used to sanitize a
// server-derived value before it goes out on the internal priority lane,
// which bypasses sendAll and hits the writer's FATAL checkFraming.
var framingStripper = strings.NewReplacer("\r", "", "\n", "", "\x00", "")

// checkFraming rejects a message whose command, parameters, prefix, or
// tags contain framing bytes.
func checkFraming(msg *ircv4.Message) error {
	if hasFramingBytes(msg.Command) || strings.IndexByte(msg.Command, ' ') != -1 {
		return ErrUnsafeFraming
	}
	if err := checkParamFraming(msg.Params); err != nil {
		return err
	}
	if msg.Prefix != nil &&
		(hasFramingBytes(msg.Prefix.Name) || hasFramingBytes(msg.Prefix.User) || hasFramingBytes(msg.Prefix.Host)) {
		return ErrUnsafeFraming
	}
	for k, v := range msg.Tags {
		if hasFramingBytes(k) || hasFramingBytes(string(v)) {
			return ErrUnsafeFraming
		}
	}
	return nil
}

func checkParamFraming(params []string) error {
	for i, p := range params {
		if hasFramingBytes(p) {
			return ErrUnsafeFraming
		}
		// A non-trailing parameter that contains a space, is empty, or begins
		// with ':' would be re-parsed by the receiver as a different boundary
		// (the serializer writes middle params verbatim, and a receiver reads
		// the first ':'-led token as the trailing arg, silently swallowing
		// the intended target and everything after it). Only the last
		// parameter is serialized as trailing and may take those forms.
		if i < len(params)-1 && (p == "" || p[0] == ':' || strings.IndexByte(p, ' ') != -1) {
			return ErrUnsafeFraming
		}
	}
	return nil
}

func (m *Manager) ChanTypes() string {
	return m.isup.ChanTypes()
}

// ISupport returns the raw value of an ISUPPORT token, or "" when the server
// does not advertise it (or advertises it without a value).
func (m *Manager) ISupport(name string) string {
	v, _ := m.isup.Raw(name)
	return v
}

// Secure reports whether the current connection is encrypted (TLS). It is
// what gates sending a secret after registration, as the handshake's own
// rule does before it: no password over a plaintext connection, even one
// the configuration explicitly allows.
func (m *Manager) Secure() bool { return m.secure.Load() }

// ChanTypesKnown reports whether the server has advertised CHANTYPES on
// this connection. Until it has, ChanTypes is only the default — after a
// reconnect, for instance, before the new connection's ISUPPORT arrives.
func (m *Manager) ChanTypesKnown() bool {
	_, ok := m.isup.Raw("CHANTYPES")
	return ok
}

// AccountExtban returns the ban-mask prefix matching a services account
// ("$R:", "~account:"), or "" when the server advertises none.
func (m *Manager) AccountExtban() string { return m.isup.AccountExtban() }

// ClientTagAllowed reports whether the server relays the client-only tag
// name (without its "+"), per ISUPPORT CLIENTTAGDENY.
func (m *Manager) ClientTagAllowed(name string) bool { return m.isup.ClientTagAllowed(name) }

// StatusPrefixes returns the ISUPPORT STATUSMSG prefix set (e.g. "~&@%+"),
// or "" when the server does not advertise it.
func (m *Manager) StatusPrefixes() string {
	v, _ := m.isup.Raw("STATUSMSG")
	return v
}

// Channel returns the topic and member snapshot of a joined channel;
// ok is false for channels we are not in (or before registration).
func (m *Manager) Channel(name string) (topic string, members []Member, ok bool) {
	return m.roster.channel(name)
}

// InChannel reports whether we are in channel (joined), whether its member
// list is complete — NAMES has been received; under no-implicit-names that
// only happens once the channel is looked at (known) — and whether nick is
// on the list.
func (m *Manager) InChannel(channel, nick string) (member, known, joined bool) {
	return m.roster.inChannel(channel, nick)
}

// ChannelPage is the transport-facing bounded roster snapshot: up to limit
// members whose folded key sorts strictly after the `after` cursor ("" =
// first page; see roster.channelPage for the paging contract). Channel stays
// available for internal callers/tests that explicitly need the full state.
func (m *Manager) ChannelPage(name string, limit int, after string) (topic string, members []Member, truncated, ok bool) {
	return m.roster.channelPage(name, limit, after)
}

// noImplicitNames reports whether the server will send no NAMES on JOIN.
// The extension was ratified 2026-03-18 as "no-implicit-names", but Ergo,
// UnrealIRCd and soju still advertise the earlier "draft/no-implicit-names"
// (ircv3.net support tables, 2026-12). Both mean the same, so both are
// requested and either one enables the lazy NAMES path.
func (m *Manager) noImplicitNames() bool {
	return m.CapEnabled("no-implicit-names") || m.CapEnabled("draft/no-implicit-names")
}

// EnsureNames requests the membership of a channel we have not fetched
// this connection. Under no-implicit-names
// (https://ircv3.net/specs/extensions/no-implicit-names, fetched
// 2026-12-17) the server sends no NAMES on JOIN, so member lists are
// fetched lazily — only for channels the user actually looks at — which
// is the point of the capability. Without the cap this is a no-op: the
// implicit NAMES already populated the roster. The reply (353/366)
// populates the roster and raises a members_changed hint as usual.
func (m *Manager) EnsureNames(channel string) {
	if !m.noImplicitNames() || !m.registered.Load() {
		return
	}
	if len(channel) > maxChannelNameBytes {
		return
	}
	key := m.isup.Fold(channel)
	m.namesMu.Lock()
	already := m.namesReq[key]
	// Bound the set (parity with whoxDone): don't grow past the cap with
	// keys for channels we never NAMES. A new key above the cap is skipped.
	if !already && len(m.namesReq) >= maxJoinedChannels {
		m.namesMu.Unlock()
		return
	}
	gen := m.namesGen // the connection generation this request belongs to
	m.namesMu.Unlock()
	if already {
		return
	}
	// Mark requested only after a successful send: a dropped NAMES
	// (full send queue) must be retried on the next view, not silently
	// swallowed leaving the roster empty.
	if err := m.Send(newMsg("NAMES", channel)); err != nil {
		return
	}
	m.namesMu.Lock()
	// Only stamp if we are still on the same connection generation. If a
	// reconnect ran resetNames between the Send above and here, the NAMES we
	// enqueued was discarded with the old send queue; stamping the fresh map
	// would suppress the re-fetch and leave this channel's roster empty for the
	// life of the new connection (the JOIN-echo delete is racy — it may land
	// before this stamp).
	if m.namesGen == gen {
		m.namesReq[key] = true
	}
	m.namesMu.Unlock()
}

func (m *Manager) resetNames() {
	m.namesMu.Lock()
	m.namesReq = make(map[string]bool)
	m.namesGen++
	m.namesMu.Unlock()
}

// SendMultiline sends a multi-line message as a draft/multiline batch.
// The whole message is validated against the server's advertised limits
// (max-lines, max-bytes, LINELEN) and enqueued atomically — it either
// goes out complete or not at all; nothing is silently truncated.
// Callers should only use this when draft/multiline is negotiated;
// otherwise send one PRIVMSG per line. tags (client-only tags such as
// +reply; may be nil) go on the opening BATCH, which is where a multiline
// message carries the tags that apply to the message as a whole.
func (m *Manager) SendMultiline(target string, lines []string, tags ircv4.Tags) error {
	lim := parseMultilineLimits(m.CapValue("draft/multiline"))
	if err := validateMultiline(target, lines, lim, m.lineLen(), m.ownPrefixLen()); err != nil {
		return err
	}
	ref := "ml" + strconv.FormatUint(m.batchSeq.Add(1), 10)
	batch := buildMultilineBatch(ref, target, lines)
	if len(tags) > 0 {
		batch[0].Tags = tags
	}
	// A batch bigger than the whole send queue can never be enqueued (even
	// when idle), so sendAll's ErrSendQueueFull would be a misleading
	// "retry later". Reject it with a clear, actionable error instead.
	if len(batch) > cap(m.out) {
		return fmt.Errorf("irc: multiline message too large to send in one batch (%d lines, local limit %d)", len(lines), cap(m.out)-2)
	}
	return m.sendAll(batch)
}

// maxReconcileTargets is a hard ceiling on how many nicks one reconcile will
// drive onto a connection, independent of the server's advertised limit. It
// mirrors the hub's add-time cap (maxMonitorsPerNetwork) so a full replacement
// stays comfortably under the send queue; a legacy over-cap persisted list is
// bounded here rather than overflowing the queue.
const maxReconcileTargets = 1024

// maxMonitorNickLen bounds a MONITOR target. Real NICKLEN tops out around
// 32; 48 additionally guarantees a full ten-nick chunk ("MONITOR + " + ten
// 48-byte nicks + nine commas + CRLF = 501 bytes) fits the default 512
// LINELEN, so no valid chunk can ever fail the send-time length check.
const maxMonitorNickLen = 48

// listBreakers are the characters that cannot be inside one item of a
// comma-separated command parameter: each would end the item, the parameter
// or the line.
const listBreakers = " ,\r\n\x00"

// ValidMonitorTarget reports whether nick is safe to persist and to place
// in a comma-separated MONITOR list: non-empty, no separator or framing
// bytes (space, comma, CR, LF, NUL), and within maxMonitorNickLen. The hub
// enforces this before persisting; SetMonitored re-applies it to already-
// persisted entries, since one bad stored value would otherwise fail its
// whole ten-nick chunk on every reconnect, silently suppressing up to nine
// valid buddies.
func ValidMonitorTarget(nick string) bool {
	return nick != "" && len(nick) <= maxMonitorNickLen && !strings.ContainsAny(nick, listBreakers)
}

// ReconcileMonitored drives the server's MONITOR list toward `desired` (the
// persisted buddy list) incrementally — the hub calls it on registration and
// after every add/remove. It diffs the desired snapshot (validated, folded-
// deduped, clamped to the effective limit) against monActive, the set actually
// watched on THIS connection, and enqueues only the delta: MONITOR - for nicks
// no longer wanted, MONITOR + for newly wanted ones. This is what gives us:
//
//   - Atomic restoration (finding: never record an unqueued command): the whole
//     delta goes out as ONE all-or-none sendAll, and monActive is updated only
//     on success — a full send queue leaves monActive unchanged and the next
//     reconcile (or reconnect) retries.
//   - Overflow promotion (finding: freed slots stay empty): removing an active
//     buddy shrinks the target's tail back into range, so the earliest
//     previously-overflowed buddy becomes a wanted addition on the same call.
//   - No MONITOR C flicker: a fresh/ reconnected connection has an empty
//     monActive, so the diff is pure additions — nothing to clear.
//
// https://ircv3.net/specs/extensions/monitor (fetched 2026-07-15).
func (m *Manager) ReconcileMonitored(desired []string) error {
	if !m.registered.Load() || !m.monitorAdvertised() {
		return nil // no MONITOR to drive
	}
	m.monActiveMu.Lock()
	defer m.monActiveMu.Unlock()
	if m.monRebuildPending {
		return m.completeMonitorRebuildLocked(desired)
	}
	return m.reconcileLocked(desired)
}

// monitorTargetLimitLocked returns the effective limit used to construct a
// desired server list, including the hard local ceiling. Caller holds
// monActiveMu.
func (m *Manager) monitorTargetLimitLocked() int {
	// Clamp to the tighter of the server limit and a hard maximum. The hard
	// cap defends against a server that advertises NO limit paired with a
	// legacy oversized persisted list (predating the hub's add-time cap): it
	// keeps even a full remove+re-add reconcile bounded, so the atomic send
	// can never exceed the write queue and become permanently unreconcilable.
	limit := m.effectiveMonitorLimitLocked()
	if limit <= 0 || limit > maxReconcileTargets {
		limit = maxReconcileTargets
	}
	return limit
}

// monitorTargetsLocked validates, fold-deduplicates, and clamps desired to the
// effective server limit. It returns both the folded membership set and wire
// spellings in persisted order. Caller holds monActiveMu.
func (m *Manager) monitorTargetsLocked(desired []string) (map[string]bool, []string) {
	limit := m.monitorTargetLimitLocked()
	targetSet := make(map[string]bool, len(desired))
	var targetOrder []string // wire spellings, in desired order, clamped to limit
	for _, n := range desired {
		if !ValidMonitorTarget(n) {
			continue
		}
		f := m.isup.Fold(n)
		if targetSet[f] {
			continue // folded duplicate
		}
		if len(targetOrder) >= limit {
			break
		}
		targetSet[f] = true
		targetOrder = append(targetOrder, n)
	}
	return targetSet, targetOrder
}

// reconcileLocked incrementally drives the server list toward desired. Caller
// holds monActiveMu.
func (m *Manager) reconcileLocked(desired []string) error {
	targetSet, targetOrder := m.monitorTargetsLocked(desired)

	// Removals: active nicks no longer in the (clamped) target.
	var removeWire, removeFolded []string
	for f, spelling := range m.monActive {
		if !targetSet[f] {
			removeWire = append(removeWire, spelling)
			removeFolded = append(removeFolded, f)
		}
	}
	// Additions: target nicks not already active.
	var addWire []string
	for _, n := range targetOrder {
		if _, active := m.monActive[m.isup.Fold(n)]; !active {
			addWire = append(addWire, n)
		}
	}
	if len(removeWire) == 0 && len(addWire) == 0 {
		return nil // already in sync
	}

	var msgs []*ircv4.Message
	for _, chunk := range chunkTargets(removeWire, 10) {
		msgs = append(msgs, newMsg("MONITOR", "-", strings.Join(chunk, ",")))
	}
	for _, chunk := range chunkTargets(addWire, 10) {
		msgs = append(msgs, newMsg("MONITOR", "+", strings.Join(chunk, ",")))
	}
	// ONE atomic enqueue: on a full queue nothing is sent and monActive stays
	// as-is, so a partial list can never be recorded as active.
	if err := m.sendAll(msgs); err != nil {
		return err
	}
	for _, f := range removeFolded {
		delete(m.monActive, f)
	}
	for _, n := range addWire {
		m.monActive[m.isup.Fold(n)] = n
	}
	return nil
}

// rebuildMonitoredLocked authoritatively replaces the server's MONITOR list.
// MONITOR C and every clamped addition are one atomic local enqueue, and the
// local active set is replaced only after that enqueue succeeds. This is used
// only to recover from an ambiguous 734; ordinary mutations remain incremental
// and avoid presence flicker. Caller holds monActiveMu.
func (m *Manager) rebuildMonitoredLocked(desired []string) error {
	_, targetOrder := m.monitorTargetsLocked(desired)
	msgs := []*ircv4.Message{newMsg("MONITOR", "C")}
	for _, chunk := range chunkTargets(targetOrder, 10) {
		msgs = append(msgs, newMsg("MONITOR", "+", strings.Join(chunk, ",")))
	}
	if err := m.sendAll(msgs); err != nil {
		return err
	}
	next := make(map[string]string, len(targetOrder))
	for _, n := range targetOrder {
		next[m.isup.Fold(n)] = n
	}
	m.monActive = next
	return nil
}

// completeMonitorRebuildLocked retries/finishes an authoritative 734 recovery.
// A failed enqueue deliberately leaves the pending flag and local active set
// untouched, so the next normal reconcile retries a clear+rebuild instead of
// applying an incremental delta to ambiguous server state. Caller holds
// monActiveMu.
func (m *Manager) completeMonitorRebuildLocked(desired []string) error {
	if err := m.rebuildMonitoredLocked(desired); err != nil {
		return err
	}
	m.monRebuildPending = false
	m.monRecovered734 = true
	m.monRecoveredCap = m.monitorTargetLimitLocked()
	return nil
}

// effectiveMonitorLimitLocked is the tighter of the ISUPPORT MONITOR limit and
// any limit a 734 revealed on this connection (some servers enforce a cap they
// don't advertise). Caller holds monActiveMu.
func (m *Manager) effectiveMonitorLimitLocked() int {
	lim := m.monitorLimit()
	if m.monLimit734 > 0 && (lim == 0 || m.monLimit734 < lim) {
		lim = m.monLimit734
	}
	return lim
}

// MonitorRejected handles ERR_MONLISTFULL (734). A 734 is not correlated to a
// particular MONITOR command, so deleting its rejected nicks from monActive is
// unsafe: a delayed numeric may refer to an add that predates a successful
// remove/re-add. Instead, the first 734 (or one revealing a tighter cap) forces
// an atomic MONITOR C + clamped rebuild, establishing known server state.
// Same-or-higher-cap repeats after that rebuild are stale under the protocol's
// authoritative-cap and ordered-command guarantees, so they are ignored rather
// than allowed to alternate rejected targets forever. A mismatched generation
// is also a no-op.
//
// limit is the AUTHORITATIVE cap from the numeric; when it is 0 (unparseable)
// we retain the existing fallback: the local active count less rejected nicks.
func (m *Manager) MonitorRejected(nicks []string, limit int, gen uint64, desired []string) error {
	m.monActiveMu.Lock()
	defer m.monActiveMu.Unlock()
	if gen != m.monGen.Load() {
		return nil // a rejection from a superseded connection — ignore
	}
	// Once an authoritative rebuild succeeded, an unparseable repeat carries
	// no evidence of a tighter cap. Ignore it rather than deriving a succession
	// of ever-smaller limits from delayed rejected-nick lists.
	if m.monRecovered734 && limit <= 0 {
		return nil
	}
	learned := limit
	if learned <= 0 {
		learned = len(m.monActive)
		seen := make(map[string]bool, len(nicks))
		for _, n := range nicks {
			f := m.isup.Fold(n)
			if _, active := m.monActive[f]; active && !seen[f] {
				learned--
				seen[f] = true
			}
		}
	}
	// Capacity can only tighten within this connection. A delayed higher-cap
	// numeric must not undo a lower cap already learned from a later command.
	if learned > 0 && (m.monLimit734 == 0 || learned < m.monLimit734) {
		m.monLimit734 = learned
	}
	effective := m.monitorTargetLimitLocked()
	if m.monRecovered734 && effective >= m.monRecoveredCap {
		return nil // stale/duplicate 734; rebuilding again could self-amplify
	}
	m.monRebuildPending = true
	return m.completeMonitorRebuildLocked(desired)
}

// monitorAdvertised reports whether the server offers MONITOR at all
// (ISUPPORT token present, with or without a limit value).
func (m *Manager) monitorAdvertised() bool {
	_, ok := m.isup.Raw("MONITOR")
	return ok
}

// monitorLimit returns the ISUPPORT MONITOR target limit, or 0 for no
// limit / not advertised.
func (m *Manager) monitorLimit() int {
	if v, ok := m.isup.Raw("MONITOR"); ok {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return 0
}

// chunkTargets splits a target list into groups of at most n.
func chunkTargets(targets []string, n int) [][]string {
	var out [][]string
	for len(targets) > 0 {
		end := n
		if end > len(targets) {
			end = len(targets)
		}
		out = append(out, targets[:end])
		targets = targets[end:]
	}
	return out
}

// RequestChatHistory asks the server for messages in target newer than
// the given resume point — scrollback resume after reconnects
// (draft/chathistory AFTER; https://ircv3.net/specs/extensions/
// chathistory, fetched 2026-12-17). No-op unless the server offers the
// cap. The msgid selector is preferred when the newest stored message
// has one and MSGREFTYPES allows it: it is an exact cursor. The timestamp
// fallback is NOT gap-free — AFTER excludes equal timestamps, so a later
// message sharing the newest stored millisecond is skipped. Accepted
// residual: it needs two messages in one millisecond straddling exactly
// the resume point, on a server that also withholds msgids. One page per
// call, clamped to the CHATHISTORY ISUPPORT limit; the hub keeps paging
// while replay batches come back full (paginated backfill).
//
// The resume point is the message to page from (HistoryAnchor).
//
// It reports whether the request was queued, as do the other CHATHISTORY
// requests below: the hub pairs each reply batch with the request that
// caused it, so it must not count one that never left.
func (m *Manager) RequestChatHistory(target string, since HistoryAnchor) bool {
	return m.requestHistory("AFTER", target, m.historySelector("AFTER", target, since))
}

// RequestHistoryBefore asks for the page of messages in target OLDER than
// the given point (CHATHISTORY BEFORE): paging back past what the local
// store holds, on the user's request.
func (m *Manager) RequestHistoryBefore(target string, before HistoryAnchor) bool {
	return m.requestHistory("BEFORE", target, m.historySelector("BEFORE", target, before))
}

// RequestHistoryLatest asks for the most recent page of target
// (CHATHISTORY LATEST <target> *) — "useful for retrieving the latest
// conversation when first joining a channel or opening a query buffer".
func (m *Manager) RequestHistoryLatest(target string) bool {
	return m.requestHistory("LATEST", target, "*")
}

// RequestHistoryTargets asks which channels and correspondents have
// history whose LATEST message falls in the window (CHATHISTORY TARGETS).
// The selectors "MUST be timestamps and not msgids". The reply is a
// draft/chathistory-targets batch of "CHATHISTORY TARGETS <name> <time>".
func (m *Manager) RequestHistoryTargets(fromMs, toMs int64) bool {
	if !m.CapEnabled("draft/chathistory") {
		return false
	}
	msg := newMsg("CHATHISTORY", "TARGETS", historyTimestamp(fromMs), historyTimestamp(toMs), strconv.Itoa(m.HistoryPageSize()))
	return m.Send(msg) == nil
}

func historyTimestamp(ms int64) string {
	return "timestamp=" + time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

// HistoryAnchor is the message a CHATHISTORY request pages from: the newest
// one held (AFTER) or the oldest (BEFORE).
type HistoryAnchor struct {
	Ms    int64  // its time, Unix milliseconds
	MsgID string // its msgid; "" when it has none
	// Leap marks a message stamped inside a leap second ("…T23:59:60.419Z",
	// the form the server-time specification itself shows). Unix time has
	// no such instant, so Ms holds the last millisecond BEFORE the leap
	// second — which is how the message is stored — and LeapMilli the
	// milliseconds within it.
	Leap      bool
	LeapMilli int
}

// timestamp is the anchor as a "timestamp=" selector. For a leap-second
// message it names the leap second itself: the stored time sits before it,
// and as an AFTER selector that would have the server send the whole leap
// second again — once more on every resume, and without msgids nothing
// tells the repeats from new messages; a full page of them could not be
// paged past at all. As a BEFORE selector it would skip the earlier part of
// that second instead.
//
// The chathistory specification (fetched 2026-12-17) gives the format as
// "timestamp=YYYY-MM-DDThh:mm:ss.sssZ, as in the server-time extension" and
// says nothing about leap seconds itself; a server that stamps :60 on its
// messages is taken to accept the same in a selector. The string is
// formatted here from numbers, never echoed from the server's tag.
func (a HistoryAnchor) timestamp() string {
	if t := time.UnixMilli(a.Ms).UTC(); a.Leap && t.Second() == 59 && a.LeapMilli >= 0 && a.LeapMilli <= 999 {
		return "timestamp=" + t.Format("2006-01-02T15:04:") + fmt.Sprintf("60.%03dZ", a.LeapMilli)
	}
	return historyTimestamp(a.Ms)
}

// historySelector builds the reference parameter of a CHATHISTORY request.
func (m *Manager) historySelector(sub, target string, a HistoryAnchor) string {
	sel, msgid := a.timestamp(), a.MsgID
	if msgid != "" {
		// Per the chathistory spec, a MISSING MSGREFTYPES means the server supports
		// both timestamp and msgid; only an explicit list that omits msgid rules it
		// out. Treat absent-token as msgid-allowed so we still get the exact-cursor
		// (same-millisecond-safe) selector against servers that don't advertise it.
		refs, hasRefs := m.isup.Raw("MSGREFTYPES")
		if !hasRefs || mechListed(refs, "msgid") {
			// Prefer the msgid selector ONLY if the line fits: a stored msgid can
			// be up to 512 bytes, which would push CHATHISTORY past LINELEN and be
			// rejected by Send — losing the backfill entirely. Fall back to the
			// already-computed timestamp selector rather than send nothing.
			cand := newMsg("CHATHISTORY", sub, target, "msgid="+msgid, strconv.Itoa(m.HistoryPageSize()))
			if checkLineLen(cand, m.lineLen()) == nil {
				sel = "msgid=" + msgid
			}
		}
	}
	return sel
}

// requestHistory sends one CHATHISTORY <sub> <target> <selector> <limit>.
func (m *Manager) requestHistory(sub, target, sel string) bool {
	if !m.CapEnabled("draft/chathistory") {
		return false
	}
	// Best-effort: a full send queue drops this backfill round. Log it rather than
	// discard silently — during a heavy reconnect the writer can favor the paced
	// rejoin JOINs long enough to fill `out` (see its sizing note), leaving a
	// history gap for this target until the next backfill/reconnect. Surfacing the
	// drop is what keeps the README's replay guarantee honest.
	err := m.Send(newMsg("CHATHISTORY", sub, target, sel, strconv.Itoa(m.HistoryPageSize())))
	if errors.Is(err, ErrSendQueueFull) {
		m.noteHistoryDrop(target)
	}
	return err == nil
}

// historyDropLogWindow rate-limits the CHATHISTORY-drop warning: at most one
// log line per window, carrying the count of drops it covers. A reconnect
// against thousands of stored query buffers (server-creatable state) could
// otherwise emit one synchronous log record per dropped target.
const historyDropLogWindow = 10 * time.Second

// noteHistoryDrop records one dropped CHATHISTORY backfill and emits the
// aggregated, rate-limited warning. The sample target is length-clamped and
// %q-quoted: it is server-derived, and raw %s would let control characters
// manipulate journal/terminal presentation.
func (m *Manager) noteHistoryDrop(target string) {
	m.dropMu.Lock()
	defer m.dropMu.Unlock()
	m.dropCount++
	now := time.Now()
	if !m.dropLogAt.IsZero() && now.Sub(m.dropLogAt) < historyDropLogWindow {
		return
	}
	log.Printf("irc[%s]: send queue full, dropped CHATHISTORY backfill for %d target(s), e.g. %.100q (history gap until next reconnect)",
		m.cfg.Name, m.dropCount, target)
	m.dropCount = 0
	m.dropLogAt = now
}

// HistoryPageSize is the per-request chathistory message limit: 100,
// lowered to the server's advertised CHATHISTORY maximum.
func (m *Manager) HistoryPageSize() int {
	limit := 100
	if v, ok := m.isup.Raw("CHATHISTORY"); ok {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n < limit {
			limit = n
		}
	}
	return limit
}

// CapEnabled reports whether an IRCv3 capability was negotiated on the
// current connection (kept current through cap-notify NEW/DEL).
func (m *Manager) CapEnabled(name string) bool {
	caps, _ := m.caps.Load().(map[string]bool)
	return caps[name]
}

// CapValue returns the advertised value of an enabled capability, or ""
// (e.g. draft/multiline's "max-bytes=4096,max-lines=24").
func (m *Manager) CapValue(name string) string {
	vals, _ := m.capVals.Load().(map[string]string)
	return vals[name]
}

func (m *Manager) setCaps(caps map[string]bool) {
	m.caps.Store(caps)
}

// handleCapNotify processes CAP NEW/DEL/ACK after registration
// (cap-notify, implicitly enabled by CAP LS 302). Returns messages to
// send. sasl appearing in NEW (when SASL is configured) is requested like
// any wanted capability and its ACK starts a re-authentication — see
// reauth.go. Values advertised by NEW (e.g. draft/multiline's
// max-bytes/max-lines) are stashed and published once the capability is
// ACKed — the ACK itself carries only names; a NEW naming a capability that
// is ALREADY enabled only updates its value. Read-loop only, so
// pendingCapVals needs no locking.
func (m *Manager) handleCapNotify(in *ircv4.Message) []*ircv4.Message {
	if len(in.Params) < 3 {
		return nil
	}
	list := in.Params[len(in.Params)-1]
	switch strings.ToUpper(in.Params[1]) {
	case "NEW":
		var req []string
		var updated map[string]string // new values of already-enabled caps
		seen := make(map[string]bool)
		for _, tok := range strings.Fields(list) {
			name, value, _ := strings.Cut(tok, "=")
			// Dedup: m.caps is only updated on the later ACK, so CapEnabled
			// can't suppress a name repeated within one CAP NEW. Without this,
			// a hostile server repeating a wanted cap hundreds of times builds
			// a multi-kilobyte CAP REQ that trips the writer's FATAL length
			// guard (the internal path has no sendAll check), looping the
			// connection.
			if !m.wantsCap(name) || seen[name] {
				continue
			}
			seen[name] = true
			if name == "sasl" && !m.CapEnabled(name) && !m.reauthAllowed() {
				// See reauth.go: TLS only, and rate-limited. Inside the
				// interval the announcement is not dropped — it may be the
				// only one we get — but answered once the interval has
				// passed (retryDeferredReauth).
				m.deferReauth(value)
				continue
			}
			if m.CapEnabled(name) {
				// "The NEW subcommand can also update the value of an
				// existing capability" (capability-negotiation, clarified
				// 2026-03-13): the cap stays enabled — no REQ, so no ACK will
				// follow — and its value is replaced now. A NEW without a
				// value clears it, as that is what the server now advertises.
				if updated == nil {
					updated = make(map[string]string)
				}
				updated[strings.Clone(name)] = strings.Clone(value)
				continue
			}
			req = append(req, name)
			if value != "" {
				// Clone: name/value are substrings of the parsed CAP line, so
				// stashing them would pin the whole (up to ~64 KiB) line in
				// this connection-lifetime map even for a short known cap name.
				m.pendingCapVals[strings.Clone(name)] = strings.Clone(value)
			} else {
				// A valueless announcement REPLACES whatever an earlier one
				// staged (say, a mechanism list whose request was NAKed): the
				// ACK must not publish a value the server no longer advertises.
				delete(m.pendingCapVals, name)
			}
		}
		m.updateCapValues(updated)
		if len(req) == 0 {
			return nil
		}
		sort.Strings(req)
		reqMsg := newMsg("CAP", "REQ", strings.Join(req, " "))
		// Dedup bounds this to the finite wanted set (well under LINELEN), but
		// validate anyway: this line takes the internal priority path, whose
		// writer length check is fatal — never feed it an over-length line.
		if checkLineLen(reqMsg, m.lineLen()) != nil {
			return nil
		}
		if seen["sasl"] && !m.CapEnabled("sasl") && slices.Contains(req, "sasl") {
			m.saslRequested = true // the ACK of THIS request may start a re-auth
		}
		return []*ircv4.Message{reqMsg}
	case "NAK":
		// The request is closed, and what it staged goes with it.
		for _, name := range strings.Fields(list) {
			delete(m.pendingCapVals, name)
			if name == "sasl" {
				m.saslRequested = false
			}
		}
	case "ACK", "DEL":
		isACK := strings.ToUpper(in.Params[1]) == "ACK"
		hadSASL := m.CapEnabled("sasl")
		hadPreAway := m.CapEnabled("draft/pre-away")
		m.applyCapChange(isACK, list)
		hasSASL := m.CapEnabled("sasl")
		if !hadPreAway && m.CapEnabled("draft/pre-away") {
			// draft/pre-away arrived after registration (CAP NEW). The
			// reconciliation done on registering had no capability to work
			// with, and nothing else would run one until attendance next
			// changes: if nobody is attached, we would stay marked present.
			m.SyncPresence()
		}
		switch {
		case hasSASL && !hadSASL:
			// The authentication layer is back and the server accepted our
			// request for it: log in again (sasl-3.2, see reauth.go).
			m.saslRequested = false
			return m.beginReauth()
		case hadSASL && !hasSASL, !isACK && slices.Contains(strings.Fields(list), "sasl"):
			// Withdrawn (also while merely requested or deferred): nothing
			// is in flight, requested or deferred any more.
			m.forgetReauth()
		}
	}
	return nil
}

// updateCapValues replaces the values of already-enabled capabilities
// (copy-on-write, like applyCapChange); an empty value clears the entry.
// The names are wanted caps, so the map stays bounded by wantedCapSet.
func (m *Manager) updateCapValues(updated map[string]string) {
	if len(updated) == 0 {
		return
	}
	oldVals, _ := m.capVals.Load().(map[string]string)
	vals := make(map[string]string, len(oldVals)+len(updated))
	for k, v := range oldVals {
		vals[k] = v
	}
	for name, v := range updated {
		if v == "" {
			delete(vals, name)
		} else {
			vals[name] = v
		}
	}
	m.capVals.Store(vals)
}

// applyCapChange updates the enabled-capability set and its values
// (both copy-on-write) from a post-registration CAP ACK or DEL list:
// an ACK publishes the value stashed from the announcing NEW, a DEL
// drops both the capability and any stale value.
func (m *Manager) applyCapChange(enable bool, list string) {
	old, _ := m.caps.Load().(map[string]bool)
	caps := make(map[string]bool, len(old))
	for k, v := range old {
		caps[k] = v
	}
	oldVals, _ := m.capVals.Load().(map[string]string)
	vals := make(map[string]string, len(oldVals))
	for k, v := range oldVals {
		vals[k] = v
	}
	for _, tok := range strings.Fields(list) {
		name, removed := strings.CutPrefix(tok, "-")
		if enable && !removed {
			// Only accept a capability we actually want (and therefore
			// ever requested). Without this, a hostile server can ACK an
			// unbounded stream of unique, unrequested names post-
			// registration, growing this copy-on-write map without limit
			// and turning each ACK into an O(n) copy (O(n²) overall) until
			// the process dies. wantedCapSet is a small finite set.
			if !m.wantsCap(name) {
				continue
			}
			// sasl is accepted only as the answer to a CAP REQ :sasl of ours
			// on this connection. An ACK nobody asked for must not flip the
			// capability on: that would start an authentication exchange at
			// the server's bidding, and a later genuine CAP NEW :sasl would
			// then look like a mere value update and be ignored.
			if name == "sasl" && !m.saslRequested {
				continue
			}
			// Clone the name (an ACK/DEL line substring) before it becomes a
			// long-lived map key, so it can't pin the parsed line. The value
			// came from pendingCapVals, already detached.
			cn := strings.Clone(name)
			caps[cn] = true
			if v, ok := m.pendingCapVals[name]; ok {
				vals[cn] = v
				delete(m.pendingCapVals, name)
			}
		} else {
			delete(vals, name)
			delete(caps, name)
			// Drop any stashed pending value too: otherwise a later CAP NEW for
			// the same cap WITHOUT a value (e.g. a bouncer restart with changed
			// config) would publish this stale value on its ACK.
			delete(m.pendingCapVals, name)
		}
	}
	m.capVals.Store(vals)
	m.setCaps(caps)
}

// Events delivers server messages and state changes. The channel is
// buffered; if the consumer stops reading, the read loop blocks
// (backpressure) rather than dropping events.
func (m *Manager) Events() <-chan Event { return m.events }

// Send queues msg for delivery on the current connection. It is
// best-effort: it fails fast while unregistered, and messages still queued
// when a connection dies are dropped rather than replayed into the next
// session.
func (m *Manager) Send(msg *ircv4.Message) error {
	return m.sendAll([]*ircv4.Message{msg})
}

// SendAll queues msgs atomically — all of them or none. For multi-message
// user actions (the multiline fallback's one-PRIVMSG-per-line) a per-message
// Send could fail midway (an oversized later line, a filled queue), leaving a
// duplicate-prone partial prefix already delivered while the composer still
// holds the whole draft.
func (m *Manager) SendAll(msgs []*ircv4.Message) error {
	return m.sendAll(msgs)
}

// sendAll enqueues msgs atomically: all of them or none (a batch must
// never go out with lines missing because the queue filled partway).
// Every message is checked against the server's line-length limit first
// — the server would truncate or reject an oversized line after we had
// already acknowledged it.
//
// sendMu is the connection-generation lifecycle lock: it serializes
// every enqueue with the registered transitions and the stale-queue
// drain (see runOnce), so a message can never be enqueued for one
// connection and consumed by the next — the registered check and the
// enqueue happen atomically with respect to disconnect and drain.
func (m *Manager) sendAll(msgs []*ircv4.Message) error {
	return m.sendAllChecked(msgs, false)
}

// ErrInsecure is returned by SendSecret when the connection the command
// would go out on is not encrypted.
var ErrInsecure = errors.New("irc: not sending a secret over an unencrypted connection")

// SendSecret queues a command that carries a secret (REGISTER's password)
// and refuses unless the connection it would go out on is encrypted. The
// check is made under the lifecycle lock, together with the registered
// check and the enqueue: a caller that looked at Secure() a moment ago may
// have been looking at the previous connection.
//
// It also reports the generation of the connection the command was queued
// on (ConnGeneration), read under the same lock: the caller can tie what it
// expects back to exactly that connection.
func (m *Manager) SendSecret(msg *ircv4.Message) (uint64, error) {
	err := m.sendAllChecked([]*ircv4.Message{msg}, true)
	return m.lastSecretGen.Load(), err
}

// ConnGeneration numbers the connection attempts: it goes up by one before
// each StateConnecting is announced. Something that was asked on
// generation n will not be answered on a later one.
func (m *Manager) ConnGeneration() uint64 { return m.connGen.Load() }

func (m *Manager) sendAllChecked(msgs []*ircv4.Message, secret bool) error {
	limit := m.lineLen()
	prefix := m.ownPrefixLen()
	for _, msg := range msgs {
		if err := checkFraming(msg); err != nil {
			return err
		}
		// Length-check the exact bytes the writer will emit: the
		// UTF8ONLY-scrubbed form, since invalid bytes inflate to U+FFFD (3x)
		// and the writer's post-scrub length check FATALLY tears the
		// connection down. A server-derived echo (e.g. a CTCP auto-reply
		// whose target is a hostile, invalid-UTF-8 nick) must be rejected
		// here rather than reach that fatal guard and loop the connection.
		// A line the server RELAYS is also checked as its recipients will
		// see it, with our source prefix in front (see ownPrefixLen).
		if err := checkLineLen(m.scrubUTF8(msg), limit); err != nil {
			return err
		}
		if relayedCommand(msg.Command) {
			if err := checkRelayedLen(m.scrubUTF8(msg), limit, prefix); err != nil {
				return err
			}
		}
	}
	m.sendMu.Lock()
	defer m.sendMu.Unlock()
	if !m.registered.Load() {
		return ErrNotConnected
	}
	if secret && !m.secure.Load() {
		return ErrInsecure
	}
	if secret {
		m.lastSecretGen.Store(m.connGen.Load()) // under sendMu, with the enqueue
	}
	if cap(m.out)-len(m.out) < len(msgs) {
		return ErrSendQueueFull
	}
	for _, msg := range msgs {
		m.out <- msg
		switch msg.Command {
		case "JOIN":
			m.noteJoinKeys(msg)
		case "AWAY":
			m.noteAway(msg, false) // the user's own (ours go through SyncPresence)
		}
	}
	return nil
}

// setRegistered flips the registration flag under the lifecycle lock,
// so in-flight sendAll calls either complete before the flip or observe
// the new state — never a stale one.
func (m *Manager) setRegistered(v bool) {
	m.sendMu.Lock()
	m.registered.Store(v)
	m.sendMu.Unlock()
}

// Run connects and reconnects until ctx is canceled.
func (m *Manager) Run(ctx context.Context) error {
	defer m.wgClose()
	bo := newBackoff(m.cfg.Backoff)
	stsBO := newBackoff(m.cfg.Backoff)
	// Load the STS policy before EVERY dial. For a PLAINTEXT-configured
	// network this is FAIL CLOSED: while the policy state is indeterminate — a
	// store read error, or a nonempty corrupt record we cannot honor — we must
	// not dial in cleartext, because an active policy may require TLS (STS
	// spec: refuse rather than downgrade). Retry with backoff until the state
	// is definitive. A TLS-configured network is already secure, so a load
	// failure there is non-blocking (best effort — its stored port is only an
	// optimization). NB: a persistently corrupt record keeps a plaintext
	// network from connecting until the sts:<host> row is cleared — that is
	// the spec-mandated cost of fail-closed, not a bug.
	for {
		for {
			err := m.loadSTS(ctx)
			if err == nil || m.cfg.TLS {
				if err != nil {
					log.Printf("irc[%s]: STS policy reload failed on an already-TLS configuration: %v", m.cfg.Name, err)
				}
				stsBO.reset()
				break
			}
			log.Printf("irc[%s]: refusing to connect until the STS policy is readable (a plaintext downgrade is unsafe): %v", m.cfg.Name, err)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(stsBO.next()):
			}
		}
		// A new connection generation, numbered BEFORE it is announced:
		// whoever handles the announcement must already see the new number
		// (see ConnGeneration).
		m.connGen.Add(1)
		m.emit(ctx, Event{Kind: EventState, State: StateConnecting})
		err := m.runOnce(ctx, bo)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// An STS upgrade is a policy-driven redial, not a failure: adopt
		// a session policy and reconnect securely right away.
		var up errSTSUpgrade
		if errors.As(err, &up) {
			m.stsMu.Lock()
			m.stsPort, m.stsUntil, m.stsLastDur = up.port, time.Time{}, 0
			m.stsSession = true
			m.stsMu.Unlock()
			continue
		}
		m.emit(ctx, Event{Kind: EventState, State: StateDisconnected, Err: err})
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(bo.next()):
		}
	}
}

// loadSTS seeds the in-memory STS policy from the persistent store. It returns
// a non-nil error ONLY when the policy state is indeterminate (store read
// error or a corrupt record); the caller fails closed on that for a plaintext
// network. A clean "no policy / expired" result returns nil.
func (m *Manager) loadSTS(ctx context.Context) error {
	if m.cfg.STS == nil {
		return nil
	}
	host, _, err := net.SplitHostPort(m.cfg.Addr)
	if err != nil {
		return nil // a malformed addr fails at dial time; nothing to load here
	}
	host = canonicalSTSHost(host)
	port, until, duration, revision, policyEpoch, ok, err := m.cfg.STS.STSPolicy(ctx, host)
	if err != nil {
		return err
	}
	m.stsMu.Lock()
	defer m.stsMu.Unlock()
	now := time.Now()
	storeActive := ok && now.Before(until)
	localActive := m.stsPort > 0 && (m.stsUntil.IsZero() || now.Before(m.stsUntil))
	if m.stsDirty && m.resolveSTSDirtyLocked(revision, policyEpoch, storeActive, localActive, until) {
		return nil
	}
	m.stsRevision, m.stsRevisionKnown = revision, true
	m.stsPolicyEpoch, m.stsPolicyEpochKnown = policyEpoch, true
	if storeActive {
		m.stsPort, m.stsUntil, m.stsLastDur = port, until, duration
		m.stsSession = false
		return nil
	}
	// Preserve an upgrade advertised on the immediately preceding insecure
	// connection: it is deliberately session-only until the secure redial
	// confirms a duration. Otherwise absence/expiry clears stale local state.
	if !m.stsSession {
		m.stsPort, m.stsUntil, m.stsLastDur = 0, time.Time{}, 0
	}
	return nil
}

// resolveSTSDirtyLocked settles a dirty (failed-write) local policy against
// the freshly loaded store state. It returns true when the local policy must
// be RETAINED — the caller adopts the store's counters and keeps everything
// else — and false when the store wins, clearing the dirty flags. Caller
// holds m.stsMu.
func (m *Manager) resolveSTSDirtyLocked(revision, policyEpoch uint64, storeActive, localActive bool, until time.Time) (retained bool) {
	// Only a changed POLICY epoch is an explicit hostname-wide update. The
	// record revision also changes when another manager merely reschedules the
	// OLD policy's expiry; treating that as authoritative would discard a
	// newer verified policy after its full write failed, creating a live STS
	// downgrade window.
	newerShared := m.stsDirtyBaseEpochKnown && policyEpoch != m.stsDirtyBaseEpoch
	if !newerShared && localActive {
		// A failed FULL write is the only verified copy of its port/duration,
		// so retain it until a semantic policy update supersedes it. A failed
		// expiry-only write can merge with the same stored policy and keep the
		// later expiry.
		if m.stsDirtyFull || !storeActive || m.stsUntil.After(until) {
			m.stsRevision, m.stsRevisionKnown = revision, true
			m.stsPolicyEpoch, m.stsPolicyEpochKnown = policyEpoch, true
			m.stsDirtyBaseEpoch, m.stsDirtyBaseEpochKnown = policyEpoch, true
			return true
		}
	}
	// A newer shared policy epoch, an expired local policy, or an equal/
	// stronger stored policy resolves the dirty state in favor of the store.
	m.stsDirty = false
	m.stsDirtyFull = false
	m.stsDirtyBaseEpochKnown = false
	return false
}

// effectiveAddr resolves where and how to connect: the configured
// address, unless an unexpired STS policy upgrades a plaintext config to
// TLS on the policy port.
func (m *Manager) effectiveAddr() (addr string, secure bool) {
	if m.cfg.TLS {
		return m.cfg.Addr, true
	}
	host, _, err := net.SplitHostPort(m.cfg.Addr)
	if err != nil {
		return m.cfg.Addr, false
	}
	m.stsMu.Lock()
	port, until := m.stsPort, m.stsUntil
	m.stsMu.Unlock()
	if port > 0 && (until.IsZero() || time.Now().Before(until)) {
		return net.JoinHostPort(host, strconv.Itoa(port)), true
	}
	return m.cfg.Addr, false
}

// applySTS handles a duration policy received on a secure connection:
// remember it (and its port — the one we are connected to), persist it,
// and keep the duration for close-time rescheduling. duration=0 clears
// the policy.
func (m *Manager) applySTS(ctx context.Context, connAddr string, d time.Duration) {
	host, _, err := net.SplitHostPort(m.cfg.Addr)
	if err != nil {
		return
	}
	host = canonicalSTSHost(host)
	_, portStr, err := net.SplitHostPort(connAddr)
	if err != nil {
		return
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return
	}
	until := time.Now().Add(d)
	m.stsMu.Lock()
	baseRevision, baseRevisionKnown := m.stsRevision, m.stsRevisionKnown
	baseEpoch, baseEpochKnown := m.stsPolicyEpoch, m.stsPolicyEpochKnown
	if d == 0 {
		m.stsPort, m.stsUntil, m.stsLastDur = 0, time.Time{}, 0
	} else {
		m.stsPort, m.stsUntil, m.stsLastDur = port, until, d
	}
	m.stsSession = false
	m.stsMu.Unlock()
	if m.cfg.STS == nil {
		return
	}
	// Persistence failures must be LOUD: the in-memory policy protects this
	// process, but if the write never landed, a restart loses downgrade
	// protection and a plaintext-configured network reconnects in cleartext.
	if d == 0 {
		revision, policyEpoch, err := m.cfg.STS.ClearSTSPolicy(ctx, host)
		m.stsMu.Lock()
		if err == nil {
			m.stsRevision, m.stsRevisionKnown = revision, true
			m.stsPolicyEpoch, m.stsPolicyEpochKnown = policyEpoch, true
		}
		m.stsDirty = false // a failed clear leaves the stronger stored policy
		m.stsDirtyFull = false
		m.stsDirtyBaseEpochKnown = false
		m.stsMu.Unlock()
		if err != nil {
			log.Printf("irc[%s]: STS policy clear failed (%v) — a stale policy may persist for %s", m.cfg.Name, err, host)
		}
		return
	}
	revision, policyEpoch, err := m.cfg.STS.SetSTSPolicy(ctx, host, port, until, d)
	m.stsMu.Lock()
	if err == nil {
		m.stsRevision, m.stsRevisionKnown = revision, true
		m.stsPolicyEpoch, m.stsPolicyEpochKnown = policyEpoch, true
		m.stsDirty = false
		m.stsDirtyFull = false
		m.stsDirtyBaseEpochKnown = false
	} else {
		// Keep the verified local policy across the reload before reconnect.
		// The base POLICY epoch lets a later semantic update supersede it while
		// an expiry-only reschedule of the old policy cannot.
		m.stsRevision, m.stsRevisionKnown = baseRevision, baseRevisionKnown
		m.stsPolicyEpoch, m.stsPolicyEpochKnown = baseEpoch, baseEpochKnown
		m.stsDirty = true
		m.stsDirtyFull = true
		m.stsDirtyBaseEpoch, m.stsDirtyBaseEpochKnown = baseEpoch, baseEpochKnown
	}
	m.stsMu.Unlock()
	if err != nil {
		log.Printf("irc[%s]: STS POLICY PERSIST FAILED (%v) — downgrade protection for %s will be lost on restart", m.cfg.Name, err, host)
	}
}

// rescheduleSTS pushes the policy expiry to now + the last advertised
// duration, as the spec requires when a connection closes.
func (m *Manager) rescheduleSTS(ctx context.Context) {
	m.stsMu.Lock()
	d, port := m.stsLastDur, m.stsPort
	revision, revisionKnown := m.stsRevision, m.stsRevisionKnown
	policyEpoch, policyEpochKnown := m.stsPolicyEpoch, m.stsPolicyEpochKnown
	dirtyFull := m.stsDirty && m.stsDirtyFull
	if d <= 0 || port == 0 {
		m.stsMu.Unlock()
		return
	}
	until := time.Now().Add(d)
	m.stsUntil = until
	m.stsMu.Unlock()
	if m.cfg.STS == nil {
		return
	}
	if dirtyFull {
		// The full policy write failed. An expiry-only CAS could persist the
		// previous port/duration and then make reload replace the newer verified
		// local policy. Keep enforcing the local extension; a later secure STS
		// advertisement retries SetSTSPolicy.
		return
	}
	if host, _, err := net.SplitHostPort(m.cfg.Addr); err == nil {
		if !revisionKnown {
			return
		}
		host = canonicalSTSHost(host)
		newRevision, applied, perr := m.cfg.STS.RescheduleSTSPolicy(context.WithoutCancel(ctx), host, revision, until)
		if perr != nil {
			m.stsMu.Lock()
			m.stsDirty = true
			m.stsDirtyFull = false
			m.stsDirtyBaseEpoch, m.stsDirtyBaseEpochKnown = policyEpoch, policyEpochKnown
			m.stsMu.Unlock()
			log.Printf("irc[%s]: STS POLICY RESCHEDULE PERSIST FAILED (%v) — downgrade protection for %s will be lost on restart", m.cfg.Name, perr, host)
			return
		}
		m.stsMu.Lock()
		if applied {
			m.stsRevision = newRevision
			m.stsRevisionKnown = true
			m.stsDirty = false
			m.stsDirtyFull = false
			m.stsDirtyBaseEpochKnown = false
		} else {
			// The local expiry extension was not persisted. Keep it dirty until
			// reload sees the store's policy epoch: a semantic Set/Clear wins,
			// while a same-policy reschedule/migration merges the later expiry.
			m.stsDirty = true
			m.stsDirtyFull = false
			m.stsDirtyBaseEpoch, m.stsDirtyBaseEpochKnown = policyEpoch, policyEpochKnown
		}
		m.stsMu.Unlock()
	}
}

func (m *Manager) emit(ctx context.Context, ev Event) {
	ev.Network = m.cfg.Name
	ev.Time = time.Now()
	ev.Gen = m.monGen.Load()
	select {
	case m.events <- ev:
	case <-ctx.Done():
	}
}

// runOnce performs one connection lifecycle: dial, register, then read
// until the connection dies or ctx is canceled.
// drainSendQueue drops messages queued for a previous connection so
// stale lines are not written into the middle of the new registration.
// Under the lifecycle lock: registered is already false, so no enqueue
// can slip in after this drain (anything sent until registration
// completes is rejected with ErrNotConnected).
func (m *Manager) drainSendQueue() {
	m.sendMu.Lock()
	defer m.sendMu.Unlock()
	for {
		select {
		case <-m.out:
		default:
			return
		}
	}
}

// applyCaps records the enabled capabilities and their advertised values
// (e.g. multiline's max-bytes/max-lines) for this connection.
func (m *Manager) applyCaps(hs *handshake) {
	m.setCaps(hs.enabled)
	vals := make(map[string]string, len(hs.enabled))
	for name := range hs.enabled {
		if v := hs.caps[name]; v != "" {
			vals[strings.Clone(name)] = v // detach the key from any parsed line
		}
	}
	m.capVals.Store(vals)
	m.pendingCapVals = make(map[string]string)
}

// rejoinList snapshots the rejoin set into JOIN messages sorted by channel
// — one JOIN per channel, carrying its key when set (RFC 2812 §3.2.1; the
// parallel-list form would tie every channel's fate to one line) — pruning
// entries that could never be sent (bad framing / over the line limit)
// from m.joined so one bad stored channel never wedges every reconnect. It
// must run BEFORE serveLoop starts, which is the only other writer of
// m.joined (trackJoinIntent) — the caller then sends the JOINs from the
// returned snapshot, concurrently with the read loop, touching no shared
// state.
func (m *Manager) rejoinList() []*ircv4.Message {
	chans := make([]string, 0, len(m.joined))
	for ch, key := range m.joined {
		if !m.rejoinable(ch, key) {
			delete(m.joined, ch)
			continue
		}
		chans = append(chans, ch)
	}
	sort.Strings(chans)
	rejoin := make([]*ircv4.Message, 0, len(chans))
	for _, ch := range chans {
		rejoin = append(rejoin, joinMsg(ch, m.joined[ch]))
	}
	return rejoin
}

// joinMsg builds "JOIN <channel> [<key>]".
func joinMsg(ch, key string) *ircv4.Message {
	if key == "" {
		return newMsg("JOIN", ch)
	}
	return newMsg("JOIN", ch, key)
}

func (m *Manager) runOnce(ctx context.Context, bo *backoff) error {
	m.drainSendQueue()

	// Reset per-connection ISUPPORT/roster/lazy-NAMES/WHOX state up front,
	// BEFORE register(): the writer checks every outbound line against the
	// ISUPPORT LINELEN, and register() drives the handshake through the
	// writer, so a stale small LINELEN carried over from a previous
	// connection would fail registration lines — and, because the reset used
	// to run only after register() returned, would never clear, bricking
	// every subsequent reconnect. All four are repopulated by the
	// 005/JOIN/353 replies of the new connection, and registration is not
	// signalled until later, so a consumer still never sees the previous
	// connection's state once "registered".
	m.isup.reset()
	m.roster.clear()
	defer m.roster.clear()
	m.resetNames()
	m.whoxDone = make(map[string]bool)
	m.reauth, m.lastReauth, m.liveSecure = nil, time.Time{}, false
	m.saslRequested, m.reauthDeferred = false, false
	m.ownMask.Store(ownIdent{})
	m.keysMu.Lock()
	m.joinKeys = make(map[string]string)
	m.keysMu.Unlock()
	// New connection: bump the generation (so a 734 buffered from the previous
	// connection is ignored), and reset the server's MONITOR list to empty with
	// no 734-limit (ReconcileMonitored re-establishes on registration).
	m.monGen.Add(1)
	m.monActiveMu.Lock()
	m.monActive = make(map[string]string)
	m.monLimit734 = 0
	m.monRebuildPending = false
	m.monRecovered734 = false
	m.monRecoveredCap = 0
	m.monActiveMu.Unlock()

	addr, secure := m.effectiveAddr()
	conn, err := m.dial(ctx, addr, secure)
	if err != nil {
		return err
	}
	// STS: whenever a secure connection closes, its policy expiry is
	// pushed to close-time + duration (a no-op without a policy).
	if secure {
		defer m.rescheduleSTS(ctx)
	}
	// Everything below is scoped to this connection: canceling cctx
	// closes the socket, which unblocks both loops.
	cctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	writerDone := make(chan struct{})
	go func() {
		<-cctx.Done()
		// A deliberate teardown (shutdown, or the network stopped from the
		// UI) says goodbye first: hold the socket open while the writer puts
		// its QUIT on the wire (see sayQuit), bounded by quitTimeout. Any
		// other cause is a dead or poisoned socket — close it at once.
		if ctx.Err() != nil {
			select {
			case <-writerDone:
			case <-time.After(quitTimeout):
			}
		}
		conn.Close()
	}()

	blr := newBoundedLineReader(conn)
	r := newLineReader(blr)
	w := ircv4.NewWriter(conn)
	if debugEnvFlag(os.Getenv("IRCTHING_DEBUG_RAW")) {
		r.debug = func(line string) {
			log.Printf("irc[%q] direction=in %s", m.cfg.Name, summarizeIRCLine(line))
		}
		w.DebugCallback = func(line string) {
			log.Printf("irc[%q] direction=out %s", m.cfg.Name, summarizeIRCLine(line))
		}
	}
	// Snapshot the rejoin set BEFORE creating the internal lane so it can be
	// sized to hold every rejoin JOIN at once (plus headroom for handshake
	// traffic). m.joined cannot change between here and the enqueue below:
	// its only other writer is serveLoop's trackJoinIntent, and serveLoop
	// hasn't started. Worst case (maxChannels=4096) this is ~32 KiB of
	// pointers for the connection's lifetime.
	rejoins := m.rejoinList()
	internal := make(chan *ircv4.Message, 16+len(rejoins))
	urgent := make(chan *ircv4.Message, 8)
	optional := make(chan *ircv4.Message, optionalLane)
	go func() {
		defer close(writerDone)
		m.writeLoop(ctx, cctx, cancel, conn, w, urgent, internal, optional)
	}()

	send := func(msgs []*ircv4.Message) error {
		for _, out := range msgs {
			select {
			case internal <- out:
			case <-cctx.Done():
				return context.Cause(cctx)
			}
		}
		return nil
	}
	lc := &liveConn{conn: conn, cctx: cctx, r: r, blr: blr, send: send, internal: internal, urgent: urgent, optional: optional, addr: addr, secure: secure}
	m.liveSecure = secure

	hs, err := m.register(ctx, lc)
	if err != nil {
		return err
	}

	m.nick.Store(hs.nick)
	m.applyCaps(hs)

	// Enqueue EVERY rejoin JOIN before exposing send-readiness. The internal
	// lane was sized for the whole set, so this is instant (no waiting on the
	// paced writer — the old inline-send-before-serveLoop design blocked the
	// read loop for minutes on a many-channel reconnect). The writer drains
	// `internal` strictly ahead of `m.out`, and user/hub traffic can only
	// enter `m.out` after setRegistered(true) below — so every JOIN reaches
	// the wire before any user message. Enqueueing after registered (as this
	// used to, from a producer loop) left a window where a PRIVMSG accepted
	// right at registration overtook the still-unqueued JOINs: sent to a
	// channel we hadn't rejoined yet, and a PART could be undone by its
	// channel's later JOIN.
	for _, join := range rejoins {
		if err := send([]*ircv4.Message{join}); err != nil {
			return err // connection scope canceled; nothing started yet
		}
	}

	// Registered-before-serveLoop closes two races: any self-JOIN processed
	// by serveLoop — our own echo AND a server/services-originated one (a
	// bouncer replaying membership right after 001, a +f forward, SVSJOIN) —
	// triggers a one-shot channel history request in the hub, and one
	// arriving before the flag flipped failed that request with
	// ErrNotConnected, a silent history gap until the next reconnect.
	defer m.setRegistered(false)
	m.setRegistered(true)
	// The backoff ladder is NOT reset here: a registration that the server
	// drops right away must keep the delay growing (see backoff.settle).
	registeredAt := time.Now()
	defer func() { bo.settle(time.Since(registeredAt)) }()
	m.emit(ctx, Event{Kind: EventState, State: StateRegistered})
	// Attendance may have changed while we were registering, or the pre-
	// registration AWAY was not possible (draft/pre-away).
	m.SyncPresence()
	// Subscriptions start empty: ask for the keys we show (draft/metadata-2).
	m.serviceMetadata(nil, lc.trySend, time.Now())

	readDone := make(chan error, 1)
	go func() {
		readDone <- m.serveLoop(ctx, lc)
	}()
	return <-readDone
}

// liveConn bundles one established connection's plumbing for the
// registration and steady-state loops.
type liveConn struct {
	conn     net.Conn
	cctx     context.Context
	r        *lineReader
	blr      *boundedLineReader
	send     func([]*ircv4.Message) error
	internal chan *ircv4.Message
	urgent   chan *ircv4.Message // top-priority, unthrottled lane (PONG)
	optional chan *ircv4.Message // lowest-priority, paced lane (see trySend)
	addr     string
	secure   bool
}

// sendUrgent queues a keepalive on the unthrottled top-priority lane so a PONG
// is never stuck behind rate-paced rejoin JOINs in the internal lane (which
// could delay it past a strict server's ping timeout). Best-effort.
func (lc *liveConn) sendUrgent(msg *ircv4.Message) {
	select {
	case lc.urgent <- msg:
	case <-lc.cctx.Done():
	}
}

// optionalLane is the capacity of the lane for optional work.
const optionalLane = 32

// trySend queues an OPTIONAL message (metadata housekeeping) and reports
// whether it could. It never blocks — the read loop uses it, and a reader
// that waits for the paced writer is not reading the server's PING.
//
// Optional messages have a lane of their own, which the writer serves last:
// after PONGs, after the protocol's own traffic on the internal lane, and
// after what the user sends. So they can neither fill the lane that required
// housekeeping (SASL re-authentication, CAP handling) queues on, nor — being
// a steady trickle in a busy channel — keep a message or a PART waiting.
func (lc *liveConn) trySend(msg *ircv4.Message) bool {
	select {
	case lc.optional <- msg:
		return true
	default:
		return false
	}
}

// flushParting waits (briefly) for queued messages to reach the wire
// before the socket is torn down.
func (lc *liveConn) flushParting() {
	deadline := time.Now().Add(500 * time.Millisecond)
	for len(lc.internal) > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	// One more beat for a message the writer has dequeued but not yet
	// written.
	time.Sleep(20 * time.Millisecond)
}

// register drives the CAP/SASL/NICK/USER exchange to 001. The whole
// exchange must finish within HandshakeTimeout.
func (m *Manager) register(ctx context.Context, lc *liveConn) (*handshake, error) {
	hs := newHandshake(&m.cfg)
	hs.secure = lc.secure
	m.secure.Store(lc.secure)
	m.resetAway()
	m.metaSyncs = make(map[string]*metaSync)
	m.metaJoinTokens, m.metaJoinAt = 0, time.Time{}
	m.metaSubscribed = false
	if err := lc.send(hs.start()); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(m.cfg.HandshakeTimeout)
	for {
		lc.conn.SetReadDeadline(deadline)
		in, err := lc.r.ReadMessage()
		if err != nil {
			return nil, fmt.Errorf("registration: %w", connError(lc.cctx, err))
		}
		out, done, err := hs.handle(in)
		if hs.sentAway { // "AWAY *" ahead of CAP END (draft/pre-away)
			hs.sentAway = false
			m.noteAway(newMsg("AWAY", "*"), true)
		}
		// A secure CAP LS carried an STS duration policy: persist it.
		if hs.stsDuration != nil {
			m.applySTS(ctx, lc.addr, *hs.stsDuration)
			hs.stsDuration = nil
		}
		// A failing handshake can still have parting words (SASL abort
		// "AUTHENTICATE *", QUIT) — flush them before the deferred cancel
		// tears down the socket.
		if sendErr := lc.send(out); sendErr != nil {
			return nil, sendErr
		}
		if err != nil {
			if len(out) > 0 {
				lc.flushParting()
			}
			return nil, fmt.Errorf("registration: %w", err)
		}
		// RPL_ISUPPORT can arrive before 001 (draft/extended-isupport, where
		// the server may then not repeat it afterwards). Apply it here
		// exactly as the serve loop does, including the reader's line limit.
		if in.Command == "005" {
			m.isup.handle(in)
			lc.blr.setLimit(m.lineLen() + maxTagBytes)
		}
		if !m.autoAwayReply(in) {
			m.emit(ctx, Event{Kind: EventMessage, Msg: in})
		}
		if done {
			return hs, nil
		}
	}
}

// serveLoop is the steady state: answer PINGs, keep ISUPPORT and the
// roster current, and emit every line to the hub. The read deadline
// doubles as the keepalive timer: after PingInterval of silence we PING,
// and if the server stays silent for PingTimeout more, the connection is
// dead.
func (m *Manager) serveLoop(ctx context.Context, lc *liveConn) error {
	// Open chathistory batches: messages tagged with these refs are
	// replayed history, not live traffic, and must not touch live state
	// (roster, nick, rejoin intent). Nested batches are not tracked —
	// servers do not nest chathistory in practice.
	histBatch := make(map[string]bool)
	ml := newMultiline() // draft/multiline reconstruction, per connection
	for {
		in, err := m.readMessage(lc)
		if err != nil {
			return err
		}
		if err := m.processLine(ctx, lc, in, histBatch, ml); err != nil {
			return err
		}
	}
}

// processLine handles one server line: protocol housekeeping, multiline
// reconstruction, chathistory-batch tracking, ISUPPORT, live-line
// processing, and the event emit. A consumed multiline batch line stops
// here (returns nil) rather than being emitted.
func (m *Manager) processLine(ctx context.Context, lc *liveConn, in *ircv4.Message, histBatch map[string]bool, ml *multiline) error {
	if err := m.serviceLine(ctx, lc, in); err != nil {
		return err
	}
	if m.autoAwayReply(in) {
		return nil // the answer to an AWAY of our own: not shown
	}
	if consumed, err := m.feedMultiline(ctx, ml, in); err != nil {
		return err
	} else if consumed {
		return nil
	}
	if err := trackChathistoryBatch(in, histBatch); err != nil {
		return err
	}
	playback := in.Tags["batch"] != "" && histBatch[clampBatchRef(in.Tags["batch"])]
	m.isup.handle(in) // 005, ignored otherwise
	if in.Command == "005" {
		// A negotiated LINELEN may legally exceed the default cap; raise
		// the reader's limit (bounded by the hard ceiling) so long-but-
		// legal lines are not cut off. Add the IRCv3 message tag budget:
		// LINELEN bounds the message + CRLF only, while tags ride on top
		// and the reader counts every wire byte.
		lc.blr.setLimit(m.lineLen() + maxTagBytes)
	}
	var affected []string
	if !playback {
		var err error
		if affected, err = m.onLiveLine(in, lc.send); err != nil {
			return err
		}
		// Someone joined a channel we are in: ask for the metadata they
		// already have (draft/metadata-2; see joinSync).
		if in.Command == "JOIN" && in.Prefix != nil && !m.isup.FoldEqual(in.Prefix.Name, m.Nick()) {
			m.joinSync(in.Prefix.Name, in.Param(0), time.Now(), lc.trySend)
		}
	}
	m.emit(ctx, Event{Kind: EventMessage, Msg: in, Affected: affected})
	return nil
}

// readMessage reads the next server line. The read deadline doubles as
// the keepalive timer: after PingInterval of silence we PING, and if the
// server stays silent for PingTimeout more, the connection is dead.
func (m *Manager) readMessage(lc *liveConn) (*ircv4.Message, error) {
	pinged := false
	for {
		idle := m.cfg.PingInterval
		if pinged {
			idle = m.cfg.PingTimeout
		}
		lc.conn.SetReadDeadline(time.Now().Add(idle))
		in, err := lc.r.ReadMessage()
		if err == nil {
			return in, nil
		}
		var ne net.Error
		if !errors.As(err, &ne) || !ne.Timeout() {
			return nil, connError(lc.cctx, err)
		}
		// A timeout mid-line means the server sent a partial line and
		// stalled: the underlying bufio reader has already discarded the
		// buffered fragment, so continuing would parse the rest of the
		// line as a corrupt standalone message. Tear the connection down
		// instead — keepalive is only for a genuinely idle (at-boundary)
		// connection.
		if lc.blr.midLine() {
			return nil, fmt.Errorf("read timeout mid-line: server stalled after a partial line")
		}
		if pinged {
			return nil, fmt.Errorf("ping timeout: no traffic for %s after keepalive PING", m.cfg.PingTimeout)
		}
		pinged = true
		// On the urgent lane, like a PONG: PingTimeout is already running, so
		// the probe must not sit behind throttled traffic. After a large
		// multiline batch the flood bucket can be minutes in debt (the batch
		// is charged, not paced — see writeBatchBody), and a PING queued on
		// the internal lane would still be waiting when the timeout declared
		// a healthy connection dead.
		lc.sendUrgent(newMsg("PING", "keepalive"))
		if err := context.Cause(lc.cctx); err != nil {
			return nil, err
		}
	}
}

// feedMultiline runs draft/multiline reconstruction: batch lines are
// buffered (consumed, not processed further) and the single
// reconstructed message is emitted when the batch closes.
func (m *Manager) feedMultiline(ctx context.Context, ml *multiline, in *ircv4.Message) (consumed bool, err error) {
	emit, consumed, err := ml.feed(in)
	if err != nil {
		return consumed, err
	}
	if emit != nil {
		m.emit(ctx, Event{Kind: EventMessage, Msg: emit})
	}
	return consumed, nil
}

// boundedPong builds the PONG answering a server PING, echoing just the
// token (the last param) bounded to the writer's line limit. Echoing an
// arbitrarily long, non-compliant token verbatim would build an
// over-length PONG that the writer rejects fatally — a remote
// reconnect-loop DoS (mirrors maxCTCPPingToken; the reader admits PING
// lines far larger than LINELEN, so the cap must live here).
//
// The budget divides by 3 to leave headroom for UTF8ONLY scrubbing, which
// the writer applies BEFORE its final length check: an invalid byte becomes
// U+FFFD (3 bytes), so a token of invalid bytes can inflate up to 3x. A cap
// near the full limit would let a scrubbed PONG exceed it and re-trigger the
// very teardown this guards. Real PONG tokens (a timestamp/cookie) are tiny,
// so the tighter cap never truncates a legitimate one.
func boundedPong(in *ircv4.Message, limit int) *ircv4.Message {
	token := ""
	if n := len(in.Params); n > 0 {
		token = in.Params[n-1]
	}
	// Strip framing bytes first: the PONG takes the internal priority lane,
	// which bypasses sendAll and reaches the writer's FATAL checkFraming.
	// irc.v4 trims only the trailing CRLF, so a PING token can still carry a
	// NUL or an embedded CR — unstripped, it would tear the connection down
	// and pin the network in a reconnect loop.
	token = framingStripper.Replace(token)
	budget := (limit - len("PONG :\r\n")) / 3
	if budget < 0 {
		budget = 0
	}
	if len(token) > budget {
		token = token[:budget]
	}
	return newMsg("PONG", token)
}

// serviceLine answers protocol housekeeping on a line: server PINGs and
// post-registration cap-notify (including its STS refresh).
func (m *Manager) serviceLine(ctx context.Context, lc *liveConn, in *ircv4.Message) error {
	if in.Command == "PING" {
		// Urgent lane: a PONG must not queue behind rate-paced rejoin JOINs.
		lc.sendUrgent(boundedPong(in, m.lineLen()))
	}
	if in.Command == "CAP" { // cap-notify: NEW/DEL after registration
		if out := m.handleCapNotify(in); len(out) > 0 {
			if err := lc.send(out); err != nil {
				return err
			}
		}
		if err := m.capNotifySTS(ctx, lc, in); err != nil {
			return err
		}
	}
	// draft/metadata-2 housekeeping: the subscription (also when the
	// capability arrives late), syncs to schedule, syncs that are due. All
	// of it non-blocking — see serviceMetadata.
	m.serviceMetadata(in, lc.trySend, time.Now())
	if m.reauthDeferred {
		// Every line the server sends (its PINGs and the replies to our
		// keepalive at the very least) is a chance to answer a deferred
		// CAP NEW :sasl once the interval has passed.
		if out := m.retryDeferredReauth(); len(out) > 0 {
			if err := lc.send(out); err != nil {
				return err
			}
		}
	}
	if m.reauth != nil { // post-registration SASL exchange in flight
		out, err := m.handleReauthLine(in)
		if len(out) > 0 {
			if sendErr := lc.send(out); sendErr != nil {
				return sendErr
			}
		}
		if err != nil {
			if len(out) > 0 {
				lc.flushParting() // let the "AUTHENTICATE *" abort out first
			}
			return err
		}
	}
	return nil
}

// trackChathistoryBatch follows chathistory BATCH open/close markers.
// maxOpenHistBatches bounds concurrently open chathistory replay batches
// a server can hold open, mirroring the multiline batch cap: a malicious
// server could otherwise stream unclosed "BATCH +ref chathistory" lines
// and grow this map (and the hub's) without bound.
const maxOpenHistBatches = 256

// maxBatchRefBytes bounds a batch reference used as a map key. Real refs are
// short opaque [A-Za-z0-9] tokens (IRCv3 batch spec); near-line-limit refs
// would otherwise pin whole parsed lines in the count-capped map.
const maxBatchRefBytes = 512

// clampBatchRef returns the map key for a batch reference. A short ref (≤512,
// every real one) is used verbatim; an over-limit ref is HASHED to a bounded key
// rather than truncated OR rejected. Truncation would alias two distinct opaque
// refs to one key; rejecting (an earlier attempt) turned a legitimate long-ref
// batch into live traffic (its open discarded, its @batch messages unmatched →
// spurious notifications). Hashing keeps distinct refs distinct AND bounded, so
// a long batch still correlates. The "\x00" prefix can't collide with a raw ref
// (NUL is forbidden in an IRC parameter). Must match internal/hub byte-for-byte.
func clampBatchRef(ref string) string {
	if len(ref) <= maxBatchRefBytes {
		return ref
	}
	sum := sha256.Sum256([]byte(ref))
	return "\x00" + hex.EncodeToString(sum[:])
}

// The BATCH open declares its reference as a plain PARAM (raw), while messages
// carry it as the `@batch` TAG, which the parser tag-UNescapes (\s->space,
// \:->; , \\->\ ...). The two forms are identical for the spec's batch-reference
// charset ([A-Za-z0-9], all escape-invariant), so a compliant server always
// correlates. Only a malformed server whose ref param contains a literal
// backslash-escape (e.g. "+a\sb" vs a message tag "a\sb" that unescapes to
// "a b") diverges; its batch then fails to correlate and its messages fall back
// to being treated as live — the same benign default as any unknown batch.
func trackChathistoryBatch(in *ircv4.Message, histBatch map[string]bool) error {
	if in.Command != "BATCH" || len(in.Params) == 0 {
		return nil
	}
	ref := in.Params[0]
	switch {
	case strings.HasPrefix(ref, "+") && in.Param(1) == "chathistory":
		if len(histBatch) >= maxOpenHistBatches {
			return fmt.Errorf("irc: too many open chathistory batches (>%d)", maxOpenHistBatches)
		}
		// Clone: the ref is a substring of the parsed line and would pin it.
		// Skip an unusable (over-limit) ref rather than storing "" as a key.
		if k := clampBatchRef(ref[1:]); k != "" {
			histBatch[strings.Clone(k)] = true
		}
	case strings.HasPrefix(ref, "-"):
		delete(histBatch, clampBatchRef(ref[1:]))
	}
	return nil
}

// capNotifySTS stores/refreshes the STS policy a CAP NEW on a secure
// connection may carry (CAP DEL never disables it, per spec).
func (m *Manager) capNotifySTS(ctx context.Context, lc *liveConn, in *ircv4.Message) error {
	if len(in.Params) < 3 || strings.ToUpper(in.Params[1]) != "NEW" {
		return nil
	}
	for _, tok := range strings.Fields(in.Params[len(in.Params)-1]) {
		name, val, _ := strings.Cut(tok, "=")
		if name != "sts" {
			continue
		}
		v := parseSTS(val)
		// Per the STS spec, an upgrade policy seen over an insecure link
		// MUST trigger a secure reconnect (the same abort the CAP LS
		// path uses). Nothing is persisted until it is verified on the
		// secure connection.
		if !lc.secure && v.port > 0 {
			return errSTSUpgrade{port: v.port}
		}
		if lc.secure && v.hasDuration {
			m.applySTS(ctx, lc.addr, v.duration)
		}
	}
	return nil
}

// onLiveLine applies a live (non-replayed) line's side effects: CTCP
// auto-replies, own-nick tracking, roster and rejoin-intent bookkeeping,
// and the WHOX query after NAMES. It returns the channels a QUIT/NICK
// affects, captured before the roster forgets the sender.
func (m *Manager) onLiveLine(in *ircv4.Message, send func([]*ircv4.Message) error) ([]string, error) {
	var affected []string
	// QUIT/NICK name no channel; capture the sender's shared channels
	// before the roster processes the message and forgets them, so the
	// hub can persist a line per buffer.
	if (in.Command == "QUIT" || in.Command == "NICK") && in.Prefix != nil {
		affected = m.roster.channelsWith(in.Prefix.Name)
		// Cap at capture: one QUIT/NICK for a nick sharing thousands of channels
		// (hostile forced-joins) would otherwise queue a ~4096-entry slice across
		// the event channel and drive that many per-buffer store writes. The hub
		// caps its fan-out to the same bound; capping here also bounds the queued
		// memory. Far above the real shared-channel count at any sane scale.
		if len(affected) > maxAffectedChannels {
			affected = affected[:maxAffectedChannels:maxAffectedChannels]
		}
	}
	if err := m.autoReply(in, send); err != nil {
		return nil, err
	}
	// Track our own nick changes, compared under the server's
	// casemapping. An over-cap "rename" is a protocol violation from a
	// hostile/broken server: fail closed (tear the connection down) rather
	// than ignore it — ignoring would leave our stored nick disagreeing with
	// the server's, and truncating would do the same (see the constant).
	if in.Command == "NICK" && in.Prefix != nil && m.isup.FoldEqual(in.Prefix.Name, m.Nick()) {
		if n := in.Param(0); n != "" {
			if len(n) > maxAuthoritativeNickBytes {
				return affected, fmt.Errorf("irc: server set a %d-byte nick (cap %d)", len(n), maxAuthoritativeNickBytes)
			}
			m.nick.Store(strings.Clone(n)) // detach from the parsed line (retained)
		}
	}
	m.noteOwnIdent(in)
	m.roster.handle(m.Nick(), in)
	if in.Command == "RENAME" {
		m.renameJoinIntent(in.Param(0), strings.Clone(in.Param(1)))
	}
	if from, to, ok := RenameRedirect(in, m.isup.IsChannel, m.isup.Fold); ok {
		// "FAIL JOIN CHANNEL_RENAMED <old> <new> :…": the channel we asked
		// for goes by another name now. Its bookkeeping moves to the new
		// name, exactly as for a RENAME we witness: the rejoin intent (so a
		// reconnect asks for the name that exists, and leaving the channel
		// under its new name is not undone by a rejoin of the old one) and
		// the key the JOIN was attempted with (so the hub's redirected JOIN
		// can carry it — see hub.followRename).
		m.renameJoinIntent(from, strings.Clone(to))
	}
	if err := m.trackJoinIntent(in); err != nil {
		return affected, err
	}
	return affected, nil
}

// MaxRedirectChannelLen bounds the channel names of a rename redirect we
// act on: what the hub is willing to store in a network's autojoin list.
const MaxRedirectChannelLen = 200

// RenameRedirect reads draft/channel-rename's answer to a JOIN of a channel
// that has been renamed —
//
//	FAIL JOIN CHANNEL_RENAMED <old> <new> :<description>
//
// — and reports the two names when the redirect is one to act on: all five
// parameters present, both names channel names (per isChannel), bounded,
// valid UTF-8, free of the bytes that would break a JOIN or the stored
// autojoin list, and different under fold. The manager (which moves its
// rejoin intent) and the hub (which joins the new name and rewrites the
// saved list) both go by this one rule, so neither can act on a redirect
// the other ignores.
func RenameRedirect(in *ircv4.Message, isChannel func(string) bool, fold func(string) string) (from, to string, ok bool) {
	if in.Command != "FAIL" || len(in.Params) < 5 || in.Params[0] != "JOIN" || in.Params[1] != "CHANNEL_RENAMED" {
		return "", "", false
	}
	from, to = in.Params[2], in.Params[3]
	for _, ch := range []string{from, to} {
		if ch == "" || len(ch) > MaxRedirectChannelLen || !isChannel(ch) ||
			strings.ContainsAny(ch, listBreakers) || !utf8.ValidString(ch) {
			return "", "", false
		}
	}
	if fold(from) == fold(to) {
		return "", "", false
	}
	return from, to, true
}

// renameJoinIntent carries a channel's per-connection bookkeeping over to
// its new name after a RENAME (draft/channel-rename): the rejoin intent and
// its key — so a reconnect rejoins the channel under the name it has now —
// and the "already asked" marks for NAMES and WHOX. Anyone may have renamed
// it; what matters is that we are in it. A new name we could not rejoin
// (framing, length — see rememberJoinIntent) is dropped from the set rather
// than stored. Read-loop only, like every other write to m.joined.
func (m *Manager) renameJoinIntent(from, to string) {
	if to == "" || !m.isup.IsChannel(to) {
		return
	}
	fromKey, toKey := m.isup.Fold(from), m.isup.Fold(to)
	for spelled, key := range m.joined {
		if m.isup.Fold(spelled) != fromKey {
			continue
		}
		delete(m.joined, spelled)
		if m.rejoinable(to, key) {
			m.joined[to] = key
		} else if m.rejoinable(to, "") {
			m.joined[to] = ""
		}
	}
	m.keysMu.Lock()
	if key, ok := m.joinKeys[fromKey]; ok {
		delete(m.joinKeys, fromKey)
		m.joinKeys[toKey] = key
	}
	m.keysMu.Unlock()
	m.namesMu.Lock()
	if asked, ok := m.namesReq[fromKey]; ok {
		delete(m.namesReq, fromKey)
		m.namesReq[toKey] = asked
	}
	m.namesMu.Unlock()
	if done, ok := m.whoxDone[fromKey]; ok {
		delete(m.whoxDone, fromKey)
		m.whoxDone[toKey] = done
	}
}

// autoReply sends the responses a live line can solicit: CTCP replies
// to queries addressed directly to us (VERSION/PING/TIME/CLIENTINFO —
// see ctcp.go; the caller excludes replays, so old queries are never
// re-answered), and the WHOX query after a channel's end-of-NAMES (the
// roster knows who is here but not their away/account state; see
// maybeWHOX).
func (m *Manager) autoReply(in *ircv4.Message, send func([]*ircv4.Message) error) error {
	if in.Command == "PRIVMSG" && m.isup.FoldEqual(in.Param(0), m.Nick()) {
		if reply := ctcpReply(in); reply != nil {
			// Best-effort via the normal (droppable, non-priority) queue,
			// NOT the internal priority lane: CTCP replies are remotely
			// inducible in unbounded quantity, so a flood must not starve
			// user/hub output. A full queue (or any send error) just
			// drops the reply.
			_ = m.Send(reply)
		}
	}
	if in.Command == "366" {
		if out := m.maybeWHOX(in.Param(1)); out != nil {
			return send([]*ircv4.Message{out})
		}
	}
	return nil
}

// whoxToken correlates our WHOX replies (354) with the roster; the spec
// allows 1–3 digits.
const whoxToken = "152"

// maybeWHOX returns the WHOX query for a channel whose NAMES just
// completed — account and away discovery for members who were already
// there when we joined (https://ircv3.net/specs/extensions/whox, fetched
// 2026-07-16; ISUPPORT WHOX gates it). Fields: t oken, n ick, f lags
// (H/G away), a ccount. Members joining later are covered by
// extended-join; changes by away-notify/account-notify. Once per channel
// per JOIN: a fresh self-JOIN re-arms it (see rememberJoinIntent).
func (m *Manager) maybeWHOX(channel string) *ircv4.Message {
	if channel == "" || len(channel) > maxChannelNameBytes {
		return nil
	}
	if _, ok := m.isup.Raw("WHOX"); !ok {
		return nil
	}
	key := m.isup.Fold(channel)
	if m.whoxDone[key] {
		return nil
	}
	// Bound the set: a hostile server can end NAMES for endlessly varying
	// channel names and grow this map for the life of the connection
	// otherwise (mirrors maxJoinedChannels). Above the cap we skip the
	// WHOX rather than track the channel.
	if len(m.whoxDone) >= maxJoinedChannels {
		return nil
	}
	// The channel name is server-supplied and the WHO goes out the internal
	// priority path, where the writer FATALLY tears the connection down on
	// an over-length or malframed line (the same trap rejoinable guards the
	// JOIN against, and boundedPong the PONG). Validate the exact bytes the
	// writer will emit — framing on the message, length on the UTF8ONLY-
	// scrubbed form — BEFORE recording the channel: a stream of oversized
	// fake 366 names must neither loop the connection nor fill whoxDone with
	// keys for WHOs that are never emitted.
	msg := newMsg("WHO", channel, "%tnfa,"+whoxToken)
	if checkFraming(msg) != nil || checkLineLen(m.scrubUTF8(msg), m.lineLen()) != nil {
		return nil
	}
	m.whoxDone[key] = true
	return msg
}

// rejoinable reports whether a JOIN for ch (with key, if any) could be
// sent at rejoin time — so a stored rejoin intent can never fatally fail
// the writer. It checks the exact bytes the writer emits: framing on the
// message, and length on the UTF8ONLY-scrubbed form (invalid bytes inflate
// to U+FFFD, 3x). Without the scrub, an invalid-UTF-8 channel name passes
// here but overflows the writer's fatal post-scrub check under UTF8ONLY,
// bricking the network on every reconnect. Against the default limit,
// since isup resets before rejoin.
func (m *Manager) rejoinable(ch, key string) bool {
	msg := joinMsg(ch, key)
	return checkFraming(msg) == nil && checkLineLen(m.scrubUTF8(msg), defaultLineLen) == nil
}

// trackJoinIntent keeps the rejoin set in step with our own JOINs and
// PARTs. Runs on the read-loop goroutine, which is the only writer of
// m.joined after construction.
func (m *Manager) trackJoinIntent(in *ircv4.Message) error {
	if in.Prefix == nil || !m.isup.FoldEqual(in.Prefix.Name, m.Nick()) {
		return nil
	}
	switch in.Command {
	case "JOIN":
		return m.rememberJoinIntent(strings.Clone(in.Param(0)))
	case "PART":
		m.forgetJoinIntent(in.Param(0))
	}
	return nil
}

// rememberJoinIntent records our own self-JOIN so the channel is rejoined
// after a reconnect. ch is already detached from the parsed line (clone: Param
// substrings alias the whole ~64 KiB line's backing array, so 4096 padded
// self-JOINs could pin ~256 MiB). Only a channel we could actually rejoin is
// stored: a spoofed self-JOIN with framing bytes or an over-length name would
// otherwise poison the never-reset rejoin set and, since the rejoin JOIN
// bypasses sendAll and hits the writer's FATAL length/framing guard, brick the
// network on every reconnect (validated against the default line limit, since
// isup is reset before rejoin). The set is bounded against a self-JOIN flood.
//
// The channel key comes from OUR outgoing JOIN (joinKeys), never from the
// echo: an explicit outgoing key (or an explicitly keyless JOIN) replaces
// what the rejoin set held, while a JOIN we did not send this way — the
// rejoin itself, a forward, SVSJOIN — leaves the stored key alone.
func (m *Manager) rememberJoinIntent(ch string) error {
	if ch == "" || !m.isup.IsChannel(ch) {
		return nil
	}
	key, known := m.joined[ch]
	explicit := false
	m.keysMu.Lock()
	if k, ok := m.joinKeys[m.isup.Fold(ch)]; ok {
		key, explicit = k, true
	}
	m.keysMu.Unlock()
	if !explicit && !known {
		// A new spelling of a seeded channel ("#Cfg" configured, "#cfg"
		// echoed by the rejoin) inherits its key, or the keyless duplicate
		// would 475 on the next reconnect. Only for a spelling not yet in
		// the set, so the scan cost is bounded by maxJoinedChannels.
		for other, k := range m.joined {
			if k != "" && m.isup.FoldEqual(other, ch) {
				key = k
				break
			}
		}
	}
	if !m.rejoinable(ch, key) {
		if key == "" || !m.rejoinable(ch, "") {
			return nil
		}
		key = "" // an unsendable key must not cost the channel its rejoin
	}
	if !known && len(m.joined) >= maxJoinedChannels {
		return fmt.Errorf("irc: joined-channel set exceeded %d", maxJoinedChannels)
	}
	if explicit {
		// The configured spelling may differ from the echo's ("#Foo" seeded,
		// "#foo" echoed): both entries rejoin, so both must carry the key.
		for other := range m.joined {
			if m.isup.FoldEqual(other, ch) {
				m.joined[other] = key
			}
		}
	}
	m.joined[ch] = key
	// A fresh self-JOIN invalidates any prior NAMES fetch: under
	// no-implicit-names the server sends no membership on JOIN, so after a
	// part/rejoin (or a forward/cycle) EnsureNames must re-request when the
	// channel is next viewed — otherwise the roster is stuck with only us.
	m.namesMu.Lock()
	delete(m.namesReq, m.isup.Fold(ch))
	m.namesMu.Unlock()
	// The same goes for the WHOX done after NAMES: a self-PART or KICK
	// dropped the channel's roster, so the members already present when we
	// come back need their account and away state fetched again
	// (account-notify: "When joining a channel, query the channel using
	// WHO"; away-notify: "Execute WHO when joining a channel"). Without
	// this they stayed blank until the next reconnect.
	delete(m.whoxDone, m.isup.Fold(ch))
	return nil
}

// forgetJoinIntent clears the rejoin intent for our own PART. PART carries a
// comma-list of channels (RFC 2812 §3.2.2); clear every one, or a multi-channel
// self-PART leaves the un-cleared channels to rejoin on the next reconnect
// against the user's intent. Fold each part ONCE into a set, then fold each
// joined key once — O(parts+joined), not the O(parts×joined) double-fold a
// nested loop would do (a spoofed self-PART with thousands of comma channels is
// otherwise a fold bomb, the class the QUIT handler guards).
func (m *Manager) forgetJoinIntent(list string) {
	parted := make(map[string]bool)
	for _, part := range strings.Split(list, ",") {
		parted[m.isup.Fold(part)] = true
	}
	for key := range m.joined {
		if parted[m.isup.Fold(key)] {
			delete(m.joined, key)
		}
	}
	m.keysMu.Lock()
	for folded := range parted {
		delete(m.joinKeys, folded)
	}
	m.keysMu.Unlock()
}

// maxJoinKeyBytes bounds a channel key we track and persist. Real KEYLEN is
// 23 (Solanum/Charybdis) to 32 (InspIRCd); mirrored by netconf's
// maxChannelKeyLen so a key the manager tracks is always storable.
const maxJoinKeyBytes = 64

// noteJoinKeys records the keys of an outgoing "JOIN <chans> [<keys>]" we
// just enqueued — the parallel comma lists of RFC 2812 §3.2.1, key i for
// channel i, none for the rest — so the self-JOIN echo (which never carries
// the key) can stamp it into the rejoin set, and the hub can persist it.
// A JOIN without keys records "" for each channel: an explicitly keyless
// join clears a stale key. Only channel names are recorded ("JOIN 0" is
// not one), and a key with separator/framing bytes or over the size cap
// is treated as absent (it could not be persisted or rejoined anyway).
func (m *Manager) noteJoinKeys(msg *ircv4.Message) {
	if msg.Command != "JOIN" || len(msg.Params) == 0 {
		return
	}
	chans := strings.Split(msg.Params[0], ",")
	var keys []string
	if len(msg.Params) > 1 {
		keys = strings.Split(msg.Params[1], ",")
	}
	m.keysMu.Lock()
	defer m.keysMu.Unlock()
	for i, ch := range chans {
		if ch == "" || !m.isup.IsChannel(ch) || len(ch) > maxChannelNameBytes {
			continue
		}
		key := ""
		if i < len(keys) && validJoinKey(keys[i]) {
			key = strings.Clone(keys[i])
		}
		folded := m.isup.Fold(ch)
		if _, known := m.joinKeys[folded]; !known && len(m.joinKeys) >= maxJoinedChannels {
			continue
		}
		m.joinKeys[folded] = key
	}
}

// validJoinKey reports whether key can ride as one JOIN parameter and be
// persisted: non-empty, no separator or framing bytes (space, comma, CR,
// LF, NUL), within maxJoinKeyBytes.
func validJoinKey(key string) bool {
	return key != "" && len(key) <= maxJoinKeyBytes && !strings.ContainsAny(key, listBreakers)
}

// ChannelKey returns the key of our most recent outgoing JOIN for channel
// on this connection ("" when it carried none or there was none). The hub
// calls it on our JOIN echo to persist the key with the autojoin entry.
func (m *Manager) ChannelKey(channel string) string {
	m.keysMu.Lock()
	defer m.keysMu.Unlock()
	return m.joinKeys[m.isup.Fold(channel)]
}

// maxJoinedChannels bounds the rejoin-intent set (see trackJoinIntent).
const maxJoinedChannels = 4096

// maxAffectedChannels caps how many shared channels one QUIT/NICK fans out to
// (system-line persistence + broadcast). Kept equal to the hub's
// maxMembershipFanout; comfortably above the real shared-channel count at the
// documented 5-networks/50-channels scale, while bounding a hostile amplifier.
const maxAffectedChannels = 128

// maxChannelNameBytes is a hard cap on a channel name used as a map key
// (whoxDone, namesReq). Real names are bounded by ISUPPORT CHANNELLEN (tens of
// bytes); this generous cap is independent of the negotiable LINELEN so a
// hostile server can't grow those count-capped maps with near-64 KiB keys
// (4096 × ~64 KiB ≈ 256 MiB). Matches maxRosterField, the roster's clamp.
const maxChannelNameBytes = maxRosterField

// maxAuthoritativeNickBytes caps the server-assigned nick we RETAIN (001's
// param, self-NICK). The stored nick is folded on nearly every incoming line
// (own-echo checks, CTCP auto-reply, persistAutojoin), so a hostile server
// that first raises LINELEN and then "renames" us to a ~64 KiB nick would turn
// each small message into hundreds of KiB of fold allocations. Real nicks are
// bounded by NICKLEN (tens of bytes); 512 is generous beyond any server.
// Fail CLOSED on violation — never truncate: a truncated stored nick would
// disagree with the prefixes the server keeps sending, silently breaking
// own-message classification everywhere.
const maxAuthoritativeNickBytes = maxRosterField

// debugEnvFlag requires an explicit affirmative value. This prevents a common
// production mistake such as IRCTHING_DEBUG_RAW=0 enabling diagnostics.
func debugEnvFlag(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// summarizeIRCLine provides useful protocol-level diagnostics without logging
// targets, hostmasks, tags, message text, PASS, or SASL transcripts. Even
// SCRAM exchanges enable offline guessing, and ordinary PRIVMSG/NOTICE content
// is private, so redacting only the obvious password commands is insufficient
// for an Internet-facing service whose logs may persist in journald/backups.
func summarizeIRCLine(line string) string {
	trimmed := strings.TrimRight(line, "\r\n")
	msg, err := ParseLine(trimmed)
	if err != nil {
		return fmt.Sprintf("command=unparseable bytes=%d", len(trimmed))
	}
	command := strings.ToUpper(msg.Command)
	if len(command) == 0 || len(command) > 16 {
		command = "invalid"
	} else {
		for _, c := range []byte(command) {
			if (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
				command = "invalid"
				break
			}
		}
	}
	return fmt.Sprintf("command=%s params=%d tags=%d prefix=%t bytes=%d",
		command, len(msg.Params), len(msg.Tags), msg.Prefix != nil, len(trimmed))
}

// writeLoop is the per-connection writer goroutine: it serializes
// handshake/PONG traffic and user messages onto the socket through the
// flood-protection token bucket. On write failure it cancels the
// connection context with the error, which the read loop reports.
func (m *Manager) writeLoop(parent, ctx context.Context, cancel context.CancelCauseFunc, conn net.Conn, w *ircv4.Writer, urgent, internal, optional <-chan *ircv4.Message) {
	tb := newTokenBucket(m.cfg.SendBurst, m.cfg.SendInterval)
	// writeOne emits one message and returns false on a fatal error (the loop
	// then exits). throttle applies the flood token bucket — NEVER to urgent
	// PONGs, which must go out immediately regardless of the rejoin pacing.
	// emit writes one message now and returns false on a fatal error (the
	// loop then exits).
	emit := func(out *ircv4.Message) bool {
		// Last-resort framing guard: no message reaches the wire with CR/LF/NUL,
		// even the internally-queued handshake/PONG lines that never pass
		// through sendAll. A tainted message tears the connection down.
		if err := checkFraming(out); err != nil {
			cancel(err)
			return false
		}
		// Line-length backstop after UTF-8 scrubbing (which can grow a line via
		// U+FFFD). Unlike framing, an over-length line is DROPPED, not fatal: a
		// mid-session 005 can lower LINELEN while a line waited in the queue,
		// and the server would reject/truncate it anyway.
		scrubbed := m.scrubUTF8(out)
		if err := checkLineLen(scrubbed, m.lineLen()); err != nil {
			log.Printf("irc[%s]: dropping over-length %s line: %v", m.cfg.Name, out.Command, err)
			return true
		}
		conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
		if err := w.WriteMessage(scrubbed); err != nil {
			cancel(fmt.Errorf("write: %w", err))
			return false
		}
		return true
	}
	// writeOne emits one message; throttle first waits for its slot in the
	// flood token bucket — NEVER applied to urgent PONGs, which must go out
	// immediately regardless of pacing, and which keep going out WHILE a
	// throttled message waits (see waitSlot).
	writeOne := func(out *ircv4.Message, throttle bool) bool {
		if throttle && !waitSlot(ctx, tb, urgent, emit) {
			return false
		}
		return emit(out)
	}
	batchOpen := false
	for {
		out, throttle, ok := nextOutbound(ctx, urgent, internal, m.out, optional)
		if !ok || !writeOne(out, throttle) {
			break
		}
		if ref, opens := clientBatchOpen(out); opens {
			batchOpen = true
			if !m.writeBatchBody(ctx, cancel, ref, tb, emit) {
				break
			}
			batchOpen = false
		}
	}
	// A QUIT written into a batch we could not finish would be one more
	// message that is "not part of the batch"; the socket just closes.
	if !batchOpen {
		m.sayQuit(parent, ctx, conn, w)
	}
}

// waitSlot reserves the next slot of the flood bucket and waits for it,
// writing any urgent line (a PONG) that arrives in the meantime. The wait
// can be long: a batch is sent back to back and charged afterwards, so the
// message following a 100-line batch waits out minutes of debt — time in
// which a server PING must still be answered, or the connection is lost to
// a ping timeout. It reports false when the connection must end.
func waitSlot(ctx context.Context, tb *tokenBucket, urgent <-chan *ircv4.Message, emit func(*ircv4.Message) bool) bool {
	d := tb.reserve(time.Now())
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
			return true
		case msg := <-urgent:
			if !emit(msg) {
				return false
			}
		}
	}
}

// clientBatchOpen reports whether msg opens a client-initiated batch
// ("BATCH +ref type …") and returns its reference.
func clientBatchOpen(msg *ircv4.Message) (ref string, ok bool) {
	if msg.Command != "BATCH" || len(msg.Params) == 0 {
		return "", false
	}
	return strings.CutPrefix(msg.Params[0], "+")
}

// batchStallTimeout bounds how long the writer waits, inside an open client
// batch, for the batch's next line. sendAll admits a batch atomically (the
// capacity check and every enqueue happen under sendMu), so the rest is
// microseconds behind the opener; a wait this long means it is never
// coming. A variable so tests need not wait it out.
var batchStallTimeout = 5 * time.Second

// writeBatchBody writes the rest of a client-initiated batch — everything
// up to and including its "BATCH -ref" — straight from the user lane, with
// nothing in between. The client-batch spec is strict: "Once a client has
// opened a batch, it MUST NOT send any messages that are not part of the
// batch, until it is closed" (https://ircv3.net/specs/extensions/
// client-batch, fetched 2026-12-17), and servers enforce it: Ergo answers a
// PONG inside a draft/multiline batch with "FAIL BATCH MULTILINE_INVALID
// :Command not allowed during a multiline batch" and discards the whole
// message. Returning to nextOutbound between lines would let exactly that
// happen, since it polls the PONG and internal lanes first.
//
// For the same reason the body is not paced line by line: a paced
// 30-line batch stays open for a minute, and a server PING arriving in that
// minute must either break the batch or go unanswered. The lines are sent
// back to back (the server advertises how many it accepts in one batch) and
// each is still CHARGED to the flood bucket, so whatever is sent next waits
// out the debt — the long-run rate is unchanged — while urgent lines keep
// being served during that wait (waitSlot).
//
// It BLOCKS for each line: the producer publishes the batch one line at a
// time and the writer can outrun it, so an empty queue is not the end of
// the batch — only its close is. Success means the matching close was
// written. If the next line does not come within batchStallTimeout the
// batch cannot be finished; the connection is torn down rather than have
// an unrelated command written into it. The timeout is on the WAIT for the
// next line only — it is re-armed for each one — so a slow or backpressured
// write of a batch that is fully queued is not mistaken for a stalled
// producer (each write has its own, longer, deadline). It reports false
// when the connection must end.
func (m *Manager) writeBatchBody(ctx context.Context, cancel context.CancelCauseFunc, ref string, tb *tokenBucket, emit func(*ircv4.Message) bool) bool {
	stall := time.NewTimer(batchStallTimeout)
	defer stall.Stop()
	for range cap(m.out) + 1 {
		stall.Reset(batchStallTimeout)
		select {
		case <-ctx.Done():
			return false
		case <-stall.C:
			cancel(fmt.Errorf("irc: client batch %q stalled: no next line within %v", ref, batchStallTimeout))
			return false
		case msg := <-m.out:
			tb.reserve(time.Now()) // charge, do not wait
			if !emit(msg) {
				return false
			}
			if msg.Command == "BATCH" && len(msg.Params) > 0 && msg.Params[0] == "-"+ref {
				return true
			}
		}
	}
	cancel(fmt.Errorf("irc: client batch %q never closed", ref))
	return false
}

// quitTimeout bounds the goodbye on a deliberate teardown: the QUIT write's
// deadline, and how long runOnce's closer holds the socket open for it.
const quitTimeout = time.Second

// quitReason is the QUIT message sent on a deliberate teardown.
const quitReason = "ircthing: disconnecting"

// sayQuit sends "QUIT :<reason>" (RFC 2812 §3.1.7) when the connection is
// being torn down deliberately — the network's own context ended (process
// shutdown, or the network stopped/edited from the UI) rather than the
// socket failing. It runs as the writer's last act, so it never races
// another write and needs no lane or throttle; the closer goroutine in
// runOnce keeps the socket open for it. Without it the server saw a bare
// TCP close and announced a read error to every shared channel. A socket
// error (any non-Canceled cause) or a same-connection teardown after a read
// failure (parent still live) has nothing to say and nowhere to say it.
func (m *Manager) sayQuit(parent, cctx context.Context, conn net.Conn, w *ircv4.Writer) {
	if parent.Err() == nil || !errors.Is(context.Cause(cctx), context.Canceled) {
		return
	}
	conn.SetWriteDeadline(time.Now().Add(quitTimeout))
	if err := w.WriteMessage(newMsg("QUIT", quitReason)); err != nil {
		log.Printf("irc[%s]: QUIT not sent: %v", m.cfg.Name, err)
	}
}

// nextOutbound blocks for the next message to write, by priority: urgent
// (PONG) > internal (handshake/rejoins) > out (user/hub). The staged
// selects — a non-blocking poll of each higher tier before widening — give
// strict priority: a PONG is never overtaken by a rate-paced JOIN, and
// neither is overtaken by a queued user message. throttle is false only
// for urgent messages (PONGs bypass the flood bucket); ok is false when
// ctx ended.
func nextOutbound(ctx context.Context, urgent, internal, out, optional <-chan *ircv4.Message) (*ircv4.Message, bool, bool) {
	select {
	case <-ctx.Done():
		return nil, false, false
	case msg := <-urgent:
		return msg, false, true
	default:
	}
	select {
	case <-ctx.Done():
		return nil, false, false
	case msg := <-urgent:
		return msg, false, true
	case msg := <-internal:
		return msg, true, true
	default:
	}
	select {
	case <-ctx.Done():
		return nil, false, false
	case msg := <-urgent:
		return msg, false, true
	case msg := <-internal:
		return msg, true, true
	case msg := <-out:
		return msg, true, true
	default:
	}
	// Nothing else is waiting: only now is the optional lane considered
	// (metadata housekeeping — see liveConn.trySend). It is paced like
	// everything throttled, and BEHIND user traffic: a steady trickle of
	// optional work must not hold up a message, a PART or a history request.
	select {
	case <-ctx.Done():
		return nil, false, false
	case msg := <-urgent:
		return msg, false, true
	case msg := <-internal:
		return msg, true, true
	case msg := <-out:
		return msg, true, true
	case msg := <-optional:
		return msg, true, true
	}
}

// scrubUTF8 enforces ISUPPORT UTF8ONLY
// (https://ircv3.net/specs/extensions/utf8-only, fetched 2026-07-16):
// once advertised, the client "MUST NOT send non-UTF-8 data to the
// server". Invalid sequences are replaced with U+FFFD rather than the
// message dropped; in practice everything we send comes from JSON and is
// already valid. Copy-on-write: the caller's message is never mutated.
func (m *Manager) scrubUTF8(msg *ircv4.Message) *ircv4.Message {
	if _, ok := m.isup.Raw("UTF8ONLY"); !ok {
		return msg
	}
	var cleaned *ircv4.Message
	for i, p := range msg.Params {
		if utf8.ValidString(p) {
			continue
		}
		if cleaned == nil {
			cp := *msg
			cp.Params = append([]string(nil), msg.Params...)
			cleaned = &cp
		}
		cleaned.Params[i] = strings.ToValidUTF8(p, "\uFFFD")
	}
	if cleaned != nil {
		return cleaned
	}
	return msg
}

// connError prefers the cause recorded on the connection context (e.g. a
// write error that closed the socket) over the secondary read error that
// closing produced.
func connError(cctx context.Context, readErr error) error {
	if cause := context.Cause(cctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return cause
	}
	return readErr
}

// dial connects to addr, with TLS when secure — usually the configured
// address/mode, unless an STS policy upgraded them (see effectiveAddr).
// A configured proxy carries the raw TCP leg; TLS runs inside the
// tunnel.
func (m *Manager) dial(ctx context.Context, addr string, secure bool) (net.Conn, error) {
	var conn net.Conn
	var err error
	if m.cfg.WireGuard != nil {
		conn, err = m.dialWireGuard(ctx, addr)
	} else if m.cfg.Proxy != "" {
		// Validated by NewManager; a parse error here cannot happen.
		proxy, perr := parseProxyURL(m.cfg.Proxy)
		if perr != nil {
			return nil, perr
		}
		conn, err = dialProxy(ctx, proxy, addr, m.cfg.DialTimeout)
	} else {
		d := &net.Dialer{Timeout: m.cfg.DialTimeout}
		conn, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return nil, err
	}
	if !secure {
		return conn, nil
	}
	return m.wrapTLS(ctx, conn, addr)
}

// dialWireGuard dials addr through this network's in-process WireGuard tunnel.
// The tunnel is expensive to stand up (userspace device + Noise
// handshake), so it is built once on first use and reused across reconnects.
// A build failure leaves wgTun nil so the next reconnect retries under backoff
// rather than caching the error forever. Target DNS resolves through the
// tunnel's in-band resolver — no local-resolver leak.
func (m *Manager) dialWireGuard(ctx context.Context, addr string) (net.Conn, error) {
	// Invariant: only the single Run goroutine builds and re-resolves a tunnel;
	// MediaDialContext merely snapshots the published pointer. Build and DNS
	// refresh can take the full DialTimeout, so they must happen before/without
	// publishing rather than while holding a lock needed by HTTP cancellation.
	tun := m.wgTun.Load()
	if tun == nil {
		// Build (incl. endpoint resolution) gets its OWN DialTimeout budget.
		bctx, cancel := m.dialCtx(ctx)
		t, err := wgdial.New(bctx, *m.cfg.WireGuard)
		cancel()
		if err != nil {
			return nil, err
		}
		tun = t
		m.wgTun.Store(t)
	} else {
		// Reconnect: best-effort endpoint refresh (DNS failover / dynamic
		// endpoint), bounded by its OWN timeout so a stalled lookup can't consume
		// the dial's budget below — on failure the existing endpoint is kept.
		rctx, cancel := m.dialCtx(ctx)
		if err := tun.Reresolve(rctx); err != nil {
			log.Printf("irc[%s]: wireguard re-resolve endpoint: %v", m.cfg.Name, err)
		}
		cancel()
	}

	// The dial gets a FRESH DialTimeout, independent of whatever the build or
	// re-resolve above consumed — a slow endpoint lookup must never hand the dial
	// an already-expired context (which would fail every reconnect identically).
	dctx, cancel := m.dialCtx(ctx)
	defer cancel()
	return tun.DialContext(dctx, addr)
}

// dialCtx derives a DialTimeout-bounded child of ctx (or a plain cancellable
// child when no timeout is configured), so each WireGuard phase — build,
// re-resolve, dial — gets its own independent budget.
func (m *Manager) dialCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if m.cfg.DialTimeout > 0 {
		return context.WithTimeout(ctx, m.cfg.DialTimeout)
	}
	return context.WithCancel(ctx)
}

// MediaDialContext dials addr through this network's LIVE WireGuard tunnel for
// an off-Run-goroutine caller (the media proxy fetching a link/image preview
// for a link seen on this network). It only atomically READS the current tunnel
// — it never builds or re-resolves one (that stays Run-goroutine-only, per the
// dialWireGuard invariant), so it can't leak a tunnel past wgClose. Returns
// an error when no tunnel is up yet (network connecting / between reconnects)
// or if it was torn down concurrently (DialContext then fails gracefully, not
// a panic); the media path turns that into a refused (no) preview rather than
// ever falling back to a direct fetch that would leak the real IP.
func (m *Manager) MediaDialContext(ctx context.Context, addr string) (net.Conn, error) {
	tun := m.wgTun.Load()
	if tun == nil {
		return nil, errors.New("irc: wireguard tunnel not available")
	}
	return tun.DialContext(ctx, addr)
}

// wgClose tears down the WireGuard tunnel if one was built. Called when Run
// returns (context cancelled), so a removed/stopped network doesn't leak the
// userspace device goroutines or its UDP socket.
func (m *Manager) wgClose() {
	t := m.wgTun.Swap(nil)
	if t != nil {
		t.Close()
	}
}

// wrapTLS negotiates TLS over an already-connected raw conn for addr. When
// TrustedFingerprints are configured, pinned fingerprints replace CA
// verification: the leaf certificate's SHA-256 must be in the trusted set
// (config validation already vetted the fingerprint format).
func (m *Manager) wrapTLS(ctx context.Context, conn net.Conn, addr string) (net.Conn, error) {
	tcfg := m.cfg.TLSConfig.Clone() // Clone on nil returns nil
	if tcfg == nil {
		tcfg = &tls.Config{}
	}
	if tcfg.ServerName == "" {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			conn.Close()
			return nil, fmt.Errorf("irc: cannot derive TLS server name from %q: %w", addr, err)
		}
		tcfg.ServerName = host
	}
	fps, _ := fingerprintSet(m.cfg.TrustedFingerprints)
	presentsClientCert := len(tcfg.Certificates) > 0 || tcfg.GetClientCertificate != nil
	if fps != nil {
		tcfg.InsecureSkipVerify = true
		if presentsClientCert {
			// SASL EXTERNAL: we will send a client certificate. Verify the
			// pin DURING the handshake via VerifyConnection (still invoked
			// under InsecureSkipVerify) — Go runs it after the server
			// certificate arrives but BEFORE our Certificate is sent, so a
			// mismatched endpoint never receives that certificate or its
			// transcript-bound proof. Without a client certificate there is
			// nothing to leak, so we verify after the handshake instead (a
			// clean close rather than a mid-handshake TLS alert).
			tcfg.VerifyConnection = func(cs tls.ConnectionState) error {
				return verifyPinned(cs.PeerCertificates, fps)
			}
		}
	}
	tconn := tls.Client(conn, tcfg)
	hctx, hcancel := context.WithTimeout(ctx, m.cfg.DialTimeout)
	defer hcancel()
	if err := tconn.HandshakeContext(hctx); err != nil {
		conn.Close()
		return nil, fmt.Errorf("tls handshake: %w", err)
	}
	if fps != nil && !presentsClientCert {
		if err := verifyPinned(tconn.ConnectionState().PeerCertificates, fps); err != nil {
			tconn.Close()
			return nil, err
		}
	}
	return tconn, nil
}

// verifyPinned checks the leaf certificate's SHA-256 against the trusted
// set. It is used both as a tls.Config.VerifyConnection hook (so a
// mismatch aborts the handshake before an EXTERNAL client certificate is
// sent) and for post-handshake verification when no client certificate is
// at stake.
func verifyPinned(certs []*x509.Certificate, fps map[string]bool) error {
	if len(certs) == 0 {
		return errors.New("tls: server presented no certificate")
	}
	sum := sha256.Sum256(certs[0].Raw)
	if fps[hex.EncodeToString(sum[:])] {
		return nil
	}
	return fmt.Errorf("tls: server certificate SHA-256 %s does not match any trusted fingerprint",
		hex.EncodeToString(sum[:]))
}
