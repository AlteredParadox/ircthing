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

// Package api provides the HTTP layer: session-cookie auth, the
// WebSocket sync endpoint (bridging connections to hub.Sessions), and the
// embedded frontend. HTTP fallbacks (media proxy, search) come later.
package api

import (
	"context"
	"crypto/cipher"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/bcrypt"

	"ircthing"
	"ircthing/internal/hub"
)

const sessionCookie = "ircthing_session"

// wsEnvelopeHeadroom is slack above the largest payload (a prefs blob)
// for the JSON envelope wrapping it (v/type/seq/data keys and quoting).
const wsEnvelopeHeadroom = 16 * 1024

// sessionRecheckInterval is how often a live WebSocket re-validates its
// session token — the EXPIRY backstop (logout and password rotation revoke
// live sockets immediately via wsCancels). Atomic (nanoseconds) so tests can
// adjust it while socket goroutines that read it are still running.
var sessionRecheckInterval atomic.Int64

func init() { sessionRecheckInterval.Store(int64(30 * time.Second)) }

// maxSessions caps concurrently valid login sessions; the oldest is
// evicted at issue time. Generous for one user across devices/tabs.
const maxSessions = 128

// pushCleanupTimeout bounds the best-effort push-subscription delete that
// runs AFTER logout has already revoked the session. It rides a detached
// context (the client may well have hung up), so it needs its own deadline
// rather than inheriting the request's.
const pushCleanupTimeout = 5 * time.Second

type Config struct {
	Username     string
	PasswordHash string        // bcrypt hash of the user's password
	SessionTTL   time.Duration // default 30 days
	// SecureCookies marks session cookies Secure (HTTPS-only). Enable
	// whenever TLS terminates in front of the binary; off by default
	// because the default deployment is plain HTTP on loopback.
	SecureCookies bool
	// PreviewsDefault is the initial state of the previews switch (true =
	// previews start on). It defaults to false (privacy-first: zero outbound
	// media fetches) unless the config explicitly enables them. Editable at
	// runtime via /api/config, which then wins.
	PreviewsDefault bool
	// Version is the build identity shown in the settings About section
	// (Makefile git-describe stamp, or the VCS revision fallback).
	Version string
	// Revision is the exact commit /source pins to when the build embeds no
	// VCS info of its own — the Docker image builds with -trimpath and no
	// .git, so buildinfo carries no vcs.revision. The release/Docker build
	// stamps it (clean by construction); native `make build` leaves it empty
	// and relies on buildinfo. See sourceURL.
	Revision string
	// TrustProxyForwarded makes the login backoff key on the X-Real-IP /
	// X-Forwarded-For client address instead of the (shared) proxy RemoteAddr.
	// Enable ONLY behind a trusted reverse proxy that sets those headers — a
	// direct-facing deployment must not honor client-settable headers.
	TrustProxyForwarded bool
}

// Server is the http.Handler for everything: /api/* plus the embedded
// frontend. Login sessions live in memory — a server restart logs
// browsers out, which is acceptable for a personal bouncer; persisting
// them would be a store migration later.
type Server struct {
	cfg Config
	hub *hub.Hub
	mux *http.ServeMux

	// Media proxy: fetchers match the source network's egress (see
	// egressForNetwork) — direct/proxy fetchers cached by proxy URL, WireGuard
	// tunnel fetchers cached by network — built lazily, so a handful of
	// networks share a small pool. The result caches
	// and the request-wide semaphore (bounding the memory-heavy fetch +
	// decode + encode span) are process-wide. mediaMu guards the fetcher
	// maps and the runtime-editable previews switch.
	mediaMu      sync.RWMutex
	previewsOn   bool
	htmlByProxy  map[string]*fetcher
	imageByProxy map[string]*fetcher
	// Tunnel fetchers for WireGuard networks, keyed by network name (their
	// dial func resolves the network's LIVE tunnel per dial, so they survive
	// reconnects). Separate from the proxy pools since they key by network,
	// not proxy URL.
	tunnelHTMLByNet  map[string]*fetcher
	tunnelImageByNet map[string]*fetcher
	// Stream fetchers for inline audio/video playback (media.go): same
	// per-proxy / per-tunnel-network pooling as the buffered fetchers, but
	// with no body cap or overall timeout (the stream handler bounds
	// progress instead).
	streamByProxy     map[string]*fetcher
	tunnelStreamByNet map[string]*fetcher
	previewCache      *ttlCache[PreviewData]
	thumbCache        *ttlCache[thumbResult]
	mediaSem          chan struct{} // image-decode concurrency (thumbnails)
	previewSem        chan struct{} // link-preview (HTML) concurrency, decoupled from decodes
	streamSem         chan struct{} // media stream relay concurrency (see streamSlots)

	// mediaTokenAEAD seals /api/media/stream tokens (media.go). Per-process
	// random key: tokens die on restart, by design.
	mediaTokenAEAD cipher.AEAD

	login *loginLimiter

	mu     sync.Mutex
	tokens map[string]time.Time // session token -> expiry
	// wsCancels tracks the cancel func of every live WebSocket by session
	// token, so revoking a token (logout, password rotation) tears its
	// sockets down IMMEDIATELY instead of waiting out the 30 s revalidation
	// ticker — a stolen already-open socket must not keep receiving IRC
	// traffic for that window. Guarded by mu (paired with tokens). The
	// ticker in wsWritePump stays as the expiry backstop.
	wsCancels map[string]map[uint64]context.CancelFunc
	wsConns   map[uint64]*websocket.Conn
	wsNextID  uint64

	// streamCancels tracks the cancel func of every in-flight session-scoped
	// media request by session token, mirroring wsCancels: the stream relay
	// (/api/media/stream) plus the preview and thumbnail fetches, which can
	// each outlive the one requireAuth check while they read a body, wait for
	// a slot, and fetch. Every token deletion funnels through
	// deleteTokenLocked, which cancels these alongside sockets — so logout,
	// password rotation, lazy expiry, and capacity eviction all tear down a
	// session's outbound work instead of letting it run to completion.
	// Guarded by mu (paired with tokens).
	streamCancels map[string]map[uint64]context.CancelFunc
	streamNextID  uint64

	// sessionTTL is the effective session-cookie lifetime in nanoseconds,
	// runtime-settable (Settings → Session). Atomic so the login path reads it
	// without the token lock.
	sessionTTL atomic.Int64

	// passwordHash is the effective bcrypt login hash: the settings-table
	// override (set via change-password) when present, else the config hash.
	// Atomic so login reads it lock-free. The config file may be a read-only
	// systemd credential, so a UI change lives in the DB, not the file.
	passwordHash atomic.Pointer[string]
	// passwordMu serializes change-password so two rotations can't both verify
	// the old password and clobber each other (leaving DB and runtime hashes
	// disagreeing). credGen bumps on every rotation; a login rechecks it before
	// issuing a token so a login that verified the just-superseded password
	// doesn't slip a session through the rotation's revoke.
	passwordMu sync.Mutex
	credGen    atomic.Uint64
	// pushMutationMu is the mutation barrier shared by push subscribe/
	// unsubscribe and password rotation's subscription wipe. Rotation
	// wipes subscriptions and revokes tokens in two steps; without this
	// barrier a stolen token could pass the subscribe auth-recheck in the
	// window between them and re-plant an endpoint that survives recovery.
	// Held around auth-recheck+store-mutation on both sides, so a
	// subscribe runs strictly before rotation (its insert is wiped) or
	// strictly after (its token is already revoked).
	pushMutationMu sync.Mutex

	// settingsMu serializes the runtime settings writes in handleSetConfig
	// (retention, session TTL). Retention is a read-modify-write — read the
	// current pair, overlay the changed dimension, store both — so two
	// concurrent PUTs would otherwise lose one dimension (last write wins), and
	// SetRetention's persist-then-install could interleave into disagreeing DB
	// and live state. One writer at a time closes both.
	settingsMu sync.Mutex

	// wsDrainMu makes closing WebSocket admission atomic with adding a handler
	// to wsWG. Without it, DrainSessions could observe a zero count and return
	// while a request concurrently called Add, letting that handler outlive the
	// store. Once wsDraining is set, WebSocket admission never reopens.
	wsDrainMu  sync.Mutex
	wsDraining bool
	// wsWG tracks live WebSocket handler goroutines so shutdown can drain them
	// before the store is closed (a hijacked WS is not tracked by http.Server
	// and its store reads/writes would otherwise race Store.Close).
	wsWG sync.WaitGroup
}

// admitWS registers a WebSocket handler unless shutdown has closed admission.
// The Add and draining transition share wsDrainMu so Add can never race the
// first Wait in DrainSessions.
func (s *Server) admitWS() bool {
	s.wsDrainMu.Lock()
	defer s.wsDrainMu.Unlock()
	if s.wsDraining {
		return false
	}
	s.wsWG.Add(1)
	return true
}

// WaitSessions blocks until every live WebSocket handler has returned, or the
// timeout elapses. Call it during shutdown AFTER the base context is canceled
// (which unblocks the read loops) and BEFORE closing the store, so no session
// goroutine touches the store after it is closed.
func (s *Server) WaitSessions(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() { s.wsWG.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// DrainSessions permits graceful cancellation first, then force-closes every
// still-tracked hijacked connection and waits definitively. Store.Close may
// run only after this returns. The graceful phase is the write pumps' 1001
// close handshake (see wsWritePump); a socket whose handshake is still
// waiting on a silent peer when the grace expires is closed by the
// library's own 5s handshake bound rather than instantly, so the total stays
// bounded at a few seconds either way.
func (s *Server) DrainSessions(grace time.Duration) {
	// Close admission before the first Wait. Any handler that won the lock is
	// already represented in wsWG; every later request receives a 503.
	s.wsDrainMu.Lock()
	s.wsDraining = true
	s.wsDrainMu.Unlock()

	if s.WaitSessions(grace) {
		return
	}
	s.mu.Lock()
	conns := make([]*websocket.Conn, 0, len(s.wsConns))
	for _, c := range s.wsConns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	for _, c := range conns {
		_ = c.CloseNow()
	}
	s.wsWG.Wait()
}

func New(cfg Config, h *hub.Hub, assets fs.FS) (*Server, error) {
	if cfg.Username == "" || cfg.PasswordHash == "" {
		return nil, errors.New("api: Username and PasswordHash are required")
	}
	if _, err := bcrypt.Cost([]byte(cfg.PasswordHash)); err != nil {
		return nil, fmt.Errorf("api: PasswordHash is not a bcrypt hash: %w", err)
	}
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = 30 * 24 * time.Hour
	}
	previewsOn, err := loadPreviews(context.Background(), h.Store(), cfg)
	if err != nil {
		return nil, err
	}
	sessionTTL, err := loadSessionTTL(context.Background(), h.Store(), cfg)
	if err != nil {
		return nil, err
	}
	s := &Server{
		cfg:               cfg,
		hub:               h,
		mux:               http.NewServeMux(),
		previewsOn:        previewsOn,
		htmlByProxy:       make(map[string]*fetcher),
		imageByProxy:      make(map[string]*fetcher),
		tunnelHTMLByNet:   make(map[string]*fetcher),
		tunnelImageByNet:  make(map[string]*fetcher),
		streamByProxy:     make(map[string]*fetcher),
		tunnelStreamByNet: make(map[string]*fetcher),
		previewCache:      newTTLCache[PreviewData](30*time.Minute, 512),
		// 30 min, matching the preview cache: a thumbnail is the longest-lived
		// server-side copy of a message's media, and redaction doesn't purge it
		// (keys are (net,url), shared across messages), so a shorter TTL bounds
		// how long a redacted image's thumbnail can linger. Thumbnails are cheap
		// to refetch; the previous 24 h only saved re-decode work.
		thumbCache: newTTLCache[thumbResult](30*time.Minute, maxThumbCache),
		mediaSem:   make(chan struct{}, mediaSlots),
		previewSem: make(chan struct{}, previewSlots),
		streamSem:  make(chan struct{}, streamSlots),
		login:      newLoginLimiter(),
		tokens:     make(map[string]time.Time),
		wsCancels:  make(map[string]map[uint64]context.CancelFunc),
		wsConns:    make(map[uint64]*websocket.Conn),

		streamCancels: make(map[string]map[uint64]context.CancelFunc),
	}
	s.sessionTTL.Store(int64(sessionTTL))
	s.mediaTokenAEAD, err = newMediaTokenAEAD()
	if err != nil {
		return nil, err
	}
	initHash, overridden, err := loadPasswordHash(context.Background(), h.Store(), cfg)
	if err != nil {
		return nil, err
	}
	if overridden {
		log.Print(passwordOverrideNotice)
	}
	s.passwordHash.Store(&initHash)
	// State-changing and media endpoints require a same-origin request (the
	// WebSocket does its own Origin check in handleWS). GET /api/config is
	// read-only and needs no CSRF guard.
	s.mux.HandleFunc("POST /api/login", s.sameSiteOnly(s.handleLogin))
	s.mux.HandleFunc("POST /api/logout", s.sameSiteOnly(s.handleLogout))
	s.mux.HandleFunc("GET /api/ws", s.handleWS)
	s.mux.HandleFunc("GET /api/config", s.requireAuth(s.handleClientConfig))
	s.mux.HandleFunc("PUT /api/config", s.sameSiteOnly(s.requireAuth(s.handleSetConfig)))
	s.mux.HandleFunc("POST /api/password", s.sameSiteOnly(s.requireAuth(s.handleChangePassword)))
	// Web Push registration (push.go). HTTP rather than WS types so the
	// service worker can re-register from pushsubscriptionchange.
	s.mux.HandleFunc("POST /api/push/subscribe", s.sameSiteOnly(s.requireAuth(s.handlePushSubscribe)))
	s.mux.HandleFunc("POST /api/push/unsubscribe", s.sameSiteOnly(s.requireAuth(s.handlePushUnsubscribe)))
	// The media endpoints are always registered; they refuse (403) at
	// runtime when previews are disabled, so the switch is editable live.
	// POST, not GET: the target URL travels in the request body so it never
	// reaches a reverse-proxy access log's query string (may carry userinfo /
	// signed params). sameSiteOnly still guards them. withMediaID is the shared
	// debug choke point: under IRCTHING_DEBUG_MEDIA it stamps the anonymized
	// per-fetch correlation ID on both endpoints' responses (see proxy.go).
	s.mux.HandleFunc("POST /api/preview", s.sameSiteOnly(s.requireAuth(withMediaID(s.handlePreview))))
	s.mux.HandleFunc("POST /api/thumb", s.sameSiteOnly(s.requireAuth(withMediaID(s.handleThumb))))
	// Inline audio/video playback (media.go). The token mint is a media
	// endpoint like preview/thumb — POST body (URL never in a query string),
	// sameSiteOnly, withMediaID for the debug correlation header. The stream
	// endpoint is GET (media elements can only GET): the query carries only
	// the SEALED token (opaque in access logs), session auth is still
	// required, and it is not state-changing, so sameSiteOnly's POST-shaped
	// Origin fallback (browsers omit Origin on GET) does not apply.
	s.mux.HandleFunc("POST /api/media/token", s.sameSiteOnly(s.requireAuth(withMediaID(s.handleMediaToken))))
	s.mux.HandleFunc("GET /api/media/stream", s.requireAuth(s.handleMediaStream))
	// AGPL §13 requires OFFERING THE SOURCE to every network user. These three
	// are deliberately UNauthenticated so anyone using a deployment can reach
	// them: /license and /third-party-licenses serve the embedded license TEXTS;
	// /source is the actual source offer — it redirects to the Corresponding
	// Source, pinned to the exact built commit when the build stamped one.
	s.mux.HandleFunc("GET /license", serveText(ircthing.License))
	s.mux.HandleFunc("GET /third-party-licenses", serveText(ircthing.ThirdPartyLicenses))
	s.mux.HandleFunc("GET /source", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, s.sourceURL(), http.StatusFound)
	})
	if assets != nil {
		s.mux.Handle("/", http.FileServerFS(assets))
	}
	return s, nil
}

// sourceBaseURL is where the Corresponding Source is published. A downstream
// fork that changes this (and rebuilds) makes /source point at ITS source, as
// AGPL §13 requires; the vcs.revision pin means users get the exact revision
// running, not a moving branch tip.
const sourceBaseURL = "https://github.com/AlteredParadox/ircthing"

// sourceURL returns the Corresponding Source location, pinned to the built
// commit ONLY for a clean build with a known commit. A dirty build
// (vcs.modified=true) runs code that no commit reflects, so pinning would
// MISLEAD — fall back to the repository root. Release builds should be clean
// and stamped so users get the exact revision; the fallback keeps §13 honest.
//
// buildinfo VCS settings are authoritative (native builds). When they carry no
// revision — a -trimpath build from a context without .git, i.e. the Docker
// image — fall back to Config.Revision, which the release/Docker build stamps
// with the exact (clean) commit.
func (s *Server) sourceURL() string {
	var biRevision string
	var dirty bool
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range bi.Settings {
			switch setting.Key {
			case "vcs.revision":
				biRevision = setting.Value
			case "vcs.modified":
				dirty = setting.Value == "true"
			}
		}
	}
	return resolveSourceURL(biRevision, dirty, s.cfg.Revision)
}

// resolveSourceURL picks the Corresponding Source location. buildinfo VCS wins
// (native builds); a dirty tree pins nothing (no commit reflects it); when
// buildinfo carries no revision — a -trimpath build from a context without
// .git, i.e. the Docker image — fall back to the build-time-stamped
// cfgRevision. Split out from sourceURL so the choice is unit-testable
// without controlling the test binary's own buildinfo.
func resolveSourceURL(biRevision string, dirty bool, cfgRevision string) string {
	if dirty {
		return sourceBaseURL
	}
	if biRevision != "" {
		return sourceBaseURL + "/tree/" + biRevision
	}
	if cfgRevision != "" {
		return sourceBaseURL + "/tree/" + cfgRevision
	}
	return sourceBaseURL
}

// serveText serves a static embedded text (license notices) as plain UTF-8.
func serveText(body []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write(body)
	}
}

// handleClientConfig returns the server-set switches the frontend needs at
// startup (currently just whether link/media previews are enabled), so the
// UI doesn't request previews the server has turned off.
// previewsEnabled reports the current (runtime-editable) previews switch.
func (s *Server) previewsEnabled() bool {
	s.mediaMu.RLock()
	defer s.mediaMu.RUnlock()
	return s.previewsOn
}

// htmlFetcherFor / imageFetcherFor return a fetcher bound to proxy (nil =
// direct), building and caching one per distinct proxy. The pool is small
// (one entry per network proxy plus direct).
func (s *Server) htmlFetcherFor(proxy *url.URL) *fetcher {
	return s.cachedFetcher(s.htmlByProxy, maxHTMLBytes, proxy, true)
}

func (s *Server) imageFetcherFor(proxy *url.URL) *fetcher {
	return s.cachedFetcher(s.imageByProxy, maxImageBytes, proxy, false)
}

// htmlFetcherForNetwork / imageFetcherForNetwork resolve how a media fetch for
// a link seen on `network` must egress and return the matching fetcher: direct,
// through the network's proxy, or through its WireGuard tunnel. They return nil
// to FAIL CLOSED (the caller sends 502) when the egress can't be safely
// determined — never a direct fetch that would leak a proxied/tunneled
// network's real IP.
func (s *Server) htmlFetcherForNetwork(ctx context.Context, network string) *fetcher {
	e := s.egressForNetwork(ctx, network)
	if !e.ok {
		return nil
	}
	if e.tunnel {
		return s.cachedTunnelFetcher(s.tunnelHTMLByNet, maxHTMLBytes, e.network, true)
	}
	return s.htmlFetcherFor(e.proxy) // nil proxy => direct
}

func (s *Server) imageFetcherForNetwork(ctx context.Context, network string) *fetcher {
	e := s.egressForNetwork(ctx, network)
	if !e.ok {
		return nil
	}
	if e.tunnel {
		return s.cachedTunnelFetcher(s.tunnelImageByNet, maxImageBytes, e.network, false)
	}
	return s.imageFetcherFor(e.proxy)
}

// cachedTunnelFetcher returns a fetcher (per network, per size) that dials
// through the network's live WireGuard tunnel. The dial func resolves the
// tunnel fresh on every dial via the hub, so the cached fetcher transparently
// follows the network across reconnects and fails closed when it is down.
func (s *Server) cachedTunnelFetcher(pool map[string]*fetcher, maxBytes int64, network string, truncate bool) *fetcher {
	s.mediaMu.RLock()
	f := pool[network]
	s.mediaMu.RUnlock()
	if f != nil {
		return f
	}
	s.mediaMu.Lock()
	defer s.mediaMu.Unlock()
	if f = pool[network]; f == nil {
		if len(pool) >= maxProxyFetchers {
			clear(pool)
		}
		f = newTunnelFetcher(maxBytes, func(ctx context.Context, addr string) (net.Conn, error) {
			return s.hub.NetworkTunnelDial(ctx, network, addr)
		})
		f.truncate = truncate // set before publish (under lock) — race-free
		pool[network] = f
	}
	return f
}

// maxProxyFetchers bounds a fetcher pool. Real deployments use a handful of
// distinct proxies (one per network, plus direct); this only bites after
// many proxy rotations over a long-lived process, at which point the pool
// is purged so obsolete fetchers — and the credential-bearing URLs keying
// them — don't accumulate. Fetchers are stateless http.Clients, so a purge
// costs only a rebuild-on-demand (in-flight requests hold their own
// fetcher pointer and are unaffected).
const maxProxyFetchers = 32

func (s *Server) cachedFetcher(pool map[string]*fetcher, maxBytes int64, proxy *url.URL, truncate bool) *fetcher {
	key := proxyString(proxy)
	s.mediaMu.RLock()
	f := pool[key]
	s.mediaMu.RUnlock()
	if f != nil {
		return f
	}
	s.mediaMu.Lock()
	defer s.mediaMu.Unlock()
	if f = pool[key]; f == nil {
		if len(pool) >= maxProxyFetchers {
			clear(pool)
		}
		f = newFetcher(maxBytes, proxy)
		f.truncate = truncate // set before publish (under lock) — race-free
		pool[key] = f
	}
	return f
}

// requireAuth wraps a handler so only authenticated sessions reach it —
// the media proxy must not become an open relay for the whole internet.
func (s *Server) requireAuth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.authed(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h(w, r)
	}
}

// cookieName is the session cookie's name. Under SecureCookies (the
// TLS-fronted deployment) it carries the __Host- prefix, which the browser
// enforces to require Secure + Path=/ + NO Domain — so a sibling subdomain
// cannot inject a parent-domain cookie of the same name to shadow the
// victim's session (a login/session denial of service). The plain-loopback
// deferral (Secure off) can't use the prefix, so it keeps the bare name.
func (s *Server) cookieName() string {
	if s.cfg.SecureCookies {
		return "__Host-" + sessionCookie
	}
	return sessionCookie
}

// sameSiteOnly refuses a cross-origin request to a state-changing / media
// endpoint (all guarded routes are POST/PUT). SameSite=Strict cookies stop
// true cross-site requests but still treat SIBLING subdomains as same-site, so
// a hostile sibling could form-POST /api/logout or trigger authenticated media
// fetches. The Sec-Fetch-Site fetch-metadata header distinguishes these:
// same-origin/none are trusted, same-site/cross-site refused.
//
// When Sec-Fetch-Site is ABSENT (an older browser or a header-stripping proxy)
// we FAIL CLOSED via Origin: browsers send Origin on every POST/PUT, even
// same-origin, so a legitimate request always carries one — a missing or
// cross-origin Origin is refused rather than waved through (which a sibling
// could otherwise exploit). A non-browser API client can supply Origin or
// Sec-Fetch-Site: same-origin. Deployment note: a fronting reverse proxy MUST
// preserve Origin (or Sec-Fetch-Site), or these endpoints refuse everything.
func (s *Server) sameSiteOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Sec-Fetch-Site") {
		case "same-origin", "none":
			// Trusted: a same-origin fetch or a direct navigation.
		case "cross-site", "same-site":
			http.Error(w, "cross-site request refused", http.StatusForbidden)
			return
		default: // absent/unknown: require a same-origin Origin (fail closed)
			if origin := r.Header.Get("Origin"); origin == "" || !s.sameOrigin(origin, r) {
				http.Error(w, "cross-origin request refused", http.StatusForbidden)
				return
			}
		}
		h(w, r)
	}
}

// sameOrigin reports whether an Origin names the same origin as the request. It
// backs BOTH the WebSocket handshake gate and sameSiteOnly's absent-Sec-Fetch-
// Site fallback. Host must always match; the scheme is compared only when it is
// reliably known (see the body) — an indeterminate scheme falls back to host-
// only so a reverse-proxy deployment isn't locked out. The residual is that on
// such a deployment a same-HOST cross-scheme Origin is accepted; the host match
// plus the authenticated SameSite=Strict cookie remain the guard.
func (s *Server) sameOrigin(origin string, r *http.Request) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host != r.Host {
		return false
	}
	// Verify the scheme ONLY when ours is reliably known: a direct TLS listener
	// (r.TLS), or X-Forwarded-Proto from a trusted proxy. Behind a TLS-terminating
	// proxy that doesn't set that header — or when behind_proxy is off — we cannot
	// know our external scheme (r.TLS is nil even though the browser reached us
	// over https), so we do NOT reject on it: host match plus the authenticated
	// SameSite=Strict session cookie remain the guard. Otherwise a normal Caddy /
	// nginx WSS deployment would be locked out of the WebSocket entirely. When the
	// scheme IS known, an http Origin on an https deployment is still refused.
	scheme := ""
	if r.TLS != nil {
		scheme = "https"
	} else if s.cfg.TrustProxyForwarded {
		scheme = r.Header.Get("X-Forwarded-Proto")
	}
	return scheme == "" || u.Scheme == scheme
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	// Browser hardening on every response. The CSP locks everything to
	// same-origin; connect-src 'self' covers the same-origin WebSocket
	// in every current browser, and nothing request-controlled (Host)
	// is interpolated into the header. style-src allows inline styles:
	// the user-CSS override feature injects a <style> element, and
	// style attributes are harmless next to a locked-down script-src
	// ('self' via default-src).
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	// Message links are attacker-controlled remote anchors; hyperlink DNS
	// prefetch would leak a DNS query for every rendered hostname without a
	// click (a viewing tracker). Chromium already disables prefetch for
	// pages served over HTTPS, so this protects the residual cases: plain-
	// HTTP access, altered browser settings, and other engines.
	// chromium.org/developers/design-documents/dns-prefetching/
	h.Set("X-DNS-Prefetch-Control", "off")
	// img-src includes blob: for thumbnails: they are fetched from the media
	// proxy as blobs and rendered from object URLs (preview.jsx), which
	// Firefox blocks under 'self' unless blob: is listed explicitly.
	h.Set("Content-Security-Policy",
		"default-src 'self'; img-src 'self' data: blob:; style-src 'self' 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	s.mux.ServeHTTP(w, r)
}

// msgTooManyAttempts is the rate-limit refusal body shared by login and
// change-password (both gate on the same login buckets). Clients match on
// this exact text; keep it stable.
const msgTooManyAttempts = "too many attempts, retry later"

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		http.Error(w, "malformed login request", http.StatusBadRequest)
		return
	}
	// Login is the one unauthenticated endpoint that burns CPU (bcrypt):
	// per-source failure backoff plus a bounded hashing semaphore keep it
	// from being a cheap exhaustion vector.
	source := s.loginSourceKey(r)
	if wait, logBlock := s.login.retryAfterLogged(source, time.Now()); wait > 0 {
		// The source is already in per-IP backoff — a sustained attempt.
		// Logged (like the credential failure below) so a fail2ban-style
		// watcher sees continued abuse even while the app stalls it — but
		// only ONCE per backoff window, so a flood of blocked requests
		// (refused before the bcrypt verify) cannot amplify into unbounded
		// journald writes.
		if logBlock {
			log.Printf("login: rate-limited from %s", source)
		}
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds()+1)))
		http.Error(w, msgTooManyAttempts, http.StatusTooManyRequests)
		return
	}
	// The global bucket is charged after the per-source check so a source
	// already in backoff cannot drain tokens from everyone else.
	if wait := s.login.globalAllow(time.Now()); wait > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds()+1)))
		http.Error(w, msgTooManyAttempts, http.StatusTooManyRequests)
		return
	}
	// Snapshot the credential generation BEFORE the (slow) bcrypt verify; if a
	// password change lands during it, the verified hash is stale — refuse to
	// mint a session that would survive the rotation's session revoke.
	gen := s.credGen.Load()
	ok, busy := s.authenticate(r.Context(), source, req.Username, req.Password)
	if busy {
		http.Error(w, "busy, retry later", http.StatusTooManyRequests)
		return
	}
	if !ok || s.credGen.Load() != gen {
		http.Error(w, "invalid credentials", http.StatusUnauthorized)
		return
	}

	token, err := s.issueToken(gen)
	if err != nil {
		// A rotation that landed between the recheck and issuance is not an
		// internal fault — treat it as a failed (stale) credential.
		if errors.Is(err, errCredRotated) {
			http.Error(w, "invalid credentials", http.StatusUnauthorized)
			return
		}
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     s.cookieName(),
		Value:    token,
		Path:     "/",
		MaxAge:   int(s.sessionTTLDur().Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		// Secure follows config: on when TLS terminates in front of the
		// binary (the recommended deployment), off for plain loopback.
		Secure: s.cfg.SecureCookies,
	})
	// Audit the successful login (proxy-aware source, like the failures)
	// so an operator can distinguish "owner signed in" from an attack in
	// the same log stream.
	log.Printf("login: authenticated from %s (user %s)", source, quoteAuthField(req.Username))
	w.WriteHeader(http.StatusNoContent)
}

// authenticate runs the bounded, constant-time credential check for one
// login attempt and records success/failure for the source's backoff.
// busy is true when no hashing slot was available.
func (s *Server) authenticate(ctx context.Context, source, username, password string) (ok, busy bool) {
	if !s.login.acquire(ctx) {
		return false, true
	}
	// Evaluate both checks unconditionally so a wrong username costs the
	// same time as a wrong password.
	userOK := subtle.ConstantTimeCompare([]byte(username), []byte(s.cfg.Username)) == 1
	passErr := bcrypt.CompareHashAndPassword([]byte(s.effectivePasswordHash()), []byte(password))
	s.login.release()
	if !userOK || passErr != nil {
		s.login.fail(source, time.Now())
		// A failed credential attempt. `source` is the rate-limiter's
		// key, which honors behind_proxy (the real client IP behind a
		// trusted reverse proxy, else the socket peer) — so a fail2ban
		// filter bans the right address. The attempted username is
		// attacker-controlled: %q escapes control chars, and it is
		// AFTER the IP so a crafted value can't shift the <HOST> capture.
		log.Printf("login: failed authentication from %s (user %s)", source, quoteAuthField(username))
		return false, false
	}
	s.login.ok(source)
	return true, false
}

// quoteAuthField renders an attacker-controlled credential field for a
// log line: length-clamped and %q-escaped so control characters and
// newlines can't inject or wrap log lines.
func quoteAuthField(v string) string {
	const limit = 96
	if len(v) > limit {
		v = v[:limit] + "…"
	}
	return fmt.Sprintf("%q", v)
}

// issueToken mints a session token, pruning expired sessions and
// evicting the oldest once the live set is at capacity, so repeated
// logins cannot grow the map without bound.
// sessionTTLDur is the effective (runtime-settable) session-cookie lifetime.
func (s *Server) sessionTTLDur() time.Duration { return time.Duration(s.sessionTTL.Load()) }

// effectivePasswordHash is the current bcrypt login hash (override or config).
func (s *Server) effectivePasswordHash() string { return *s.passwordHash.Load() }

// errCredRotated reports that the login credentials changed between a login's
// pre-verify snapshot and token issuance, so the just-verified session must not
// be minted.
var errCredRotated = errors.New("api: credentials rotated during login")

// randomToken mints a fresh 256-bit session token.
func randomToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func (s *Server) issueToken(gen uint64) (string, error) {
	token, err := randomToken()
	if err != nil {
		return "", err
	}
	now := time.Now()
	var cancels []context.CancelFunc
	s.mu.Lock()
	// Close the rotation race: handleChangePassword bumps credGen and revokes
	// every session under this same s.mu. If it committed after the caller's
	// snapshot, refuse — otherwise a login that verified the OLD hash could
	// insert a token the revoke loop has already passed.
	if s.credGen.Load() != gen {
		s.mu.Unlock()
		return "", errCredRotated
	}
	for t, exp := range s.tokens {
		if now.After(exp) {
			cancels = append(cancels, s.deleteTokenLocked(t)...)
		}
	}
	for len(s.tokens) >= maxSessions {
		oldest, oldestExp := "", time.Time{}
		for t, exp := range s.tokens {
			if oldest == "" || exp.Before(oldestExp) {
				oldest, oldestExp = t, exp
			}
		}
		cancels = append(cancels, s.deleteTokenLocked(oldest)...)
	}
	s.tokens[token] = now.Add(s.sessionTTLDur())
	s.mu.Unlock()
	// Expired/evicted sessions may still have open sockets; drop them now
	// rather than leaving them to the revalidation ticker.
	for _, cancel := range cancels {
		cancel()
	}
	return token, nil
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	// The client sends this device's push endpoint so logout can delete
	// its subscription SERVER-SIDE and authoritatively — client-side
	// browser unsubscribe is best-effort and can fail, leaving a
	// signed-out (shared) machine still receiving IRC content. Optional:
	// an empty/absent endpoint just skips the deletion.
	var body struct {
		PushEndpoint string `json:"push_endpoint"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body)

	// Hold the push-mutation barrier across BOTH the subscription delete
	// AND the token revocation, so a concurrent registration cannot land
	// between them with the about-to-be-revoked token.
	s.pushMutationMu.Lock()
	// Evaluate auth WHILE holding the barrier, immediately before the delete.
	// Only an AUTHENTICATED logout may delete a subscription: logout is not
	// auth-gated (it must still clear the cookie for an expired session), so
	// without this an unauthenticated same-origin request could delete a
	// subscription by (secret) endpoint. Checking under the lock also closes
	// a TOCTOU: a request validated just before a concurrent logout/rotation
	// must not resume after it and delete an endpoint a NEW session
	// re-registered under the same string.
	deletePush := body.PushEndpoint != "" && s.authed(r)

	// Revoke FIRST, and unconditionally. Push cleanup is auxiliary and
	// fallible (a store error, a canceled request context); when it ran first
	// its error return skipped token deletion, socket/stream cancellation AND
	// the cookie, so a routine database hiccup left a copied token fully live
	// after the owner believed they had signed out. Revocation now cannot be
	// skipped by an auxiliary failure. Both still happen under
	// pushMutationMu, preserving the barrier: a concurrent registration
	// cannot land between them with the about-to-be-revoked token.
	var cancels []context.CancelFunc
	if c, err := r.Cookie(s.cookieName()); err == nil {
		// deleteTokenLocked tears down this token's live WebSockets NOW — the
		// write pump's 30 s revalidation ticker would otherwise let an
		// already-open (possibly stolen) socket keep receiving and sending
		// IRC traffic after logout.
		s.mu.Lock()
		cancels = s.deleteTokenLocked(c.Value)
		s.mu.Unlock()
	}
	var pushErr error
	if deletePush {
		// context.WithoutCancel: the session is already revoked, so this
		// cleanup must not be abandoned just because the client hung up on
		// the logout request — that would strand a subscription that keeps
		// delivering IRC content to a signed-out (possibly shared) machine.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), pushCleanupTimeout)
		pushErr = s.hub.Store().DeletePushSubscription(ctx, body.PushEndpoint)
		cancel()
		if pushErr == nil {
			// Abort any in-flight delivery to the just-deleted endpoint.
			s.hub.BumpPushEpoch()
		}
	}
	s.pushMutationMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	if deletePush && pushErr == nil {
		refreshPushCountDetached(s.hub)
	}
	// The deletion cookie carries the same attributes as the session
	// cookie so every browser treats it as the same cookie. Set before any
	// status write, so it lands on the failure response below too — the
	// session IS gone in both cases.
	http.SetCookie(w, &http.Cookie{
		Name: s.cookieName(), Value: "", Path: "/", MaxAge: -1, HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Secure: s.cfg.SecureCookies,
	})
	if pushErr != nil {
		// Still reported as a failure: the sign-out succeeded, but this
		// device may keep receiving notifications, which the user needs to
		// know about. The status no longer implies the session survived.
		log.Printf("logout: deleting push subscription: %v", pushErr)
		http.Error(w, "signed out, but removing this device's push subscription failed",
			http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) authed(r *http.Request) bool {
	c, err := r.Cookie(s.cookieName())
	if err != nil {
		return false
	}
	return s.tokenValid(c.Value)
}

// tokenValid reports whether a session token is still live — used on every
// authenticated request and to revoke an already-open WebSocket after
// logout or expiry. An expired token is deleted AND its live sockets and
// streams are canceled (deleteTokenLocked) — note the expiry itself is
// passive: teardown happens when the expiry is next OBSERVED. The observers
// are this check on any authenticated request, each open WebSocket's
// revalidation ticker (wsWritePump), and issueToken's pruning at login;
// there is no global timer, so an expired token with none of those active
// lingers (with its streams) until one occurs or the token is explicitly
// revoked.
func (s *Server) tokenValid(token string) bool {
	var cancels []context.CancelFunc
	s.mu.Lock()
	expiry, ok := s.tokens[token]
	if ok && time.Now().After(expiry) {
		cancels = s.deleteTokenLocked(token)
		ok = false
	}
	s.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	return ok
}

// registerWSCancel records a live socket's cancel func under its session
// token and returns the matching unregister. It VALIDATES the token under the
// same lock: authentication happened before the WebSocket upgrade, and a
// logout/rotation landing in that window has already deleted the token — its
// cancel sweep ran before this registration, so registering blind would leave
// the socket live until the ticker. ok=false means the token is gone/expired
// and the handler must refuse the socket.
func (s *Server) registerWSCancel(token string, cancel context.CancelFunc, conn *websocket.Conn) (unregister func(), ok bool) {
	if token == "" {
		return func() {
			// Intentionally empty: registration was refused, so there is
			// nothing to unregister — a no-op lets the caller defer the
			// unregister unconditionally.
		}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	expiry, live := s.tokens[token]
	if !live || time.Now().After(expiry) {
		return func() {
			// Intentionally empty: no cancel func was recorded for this
			// dead/expired token, so the unregister has nothing to undo.
		}, false
	}
	id := s.wsNextID
	s.wsNextID++
	m := s.wsCancels[token]
	if m == nil {
		m = make(map[uint64]context.CancelFunc)
		s.wsCancels[token] = m
	}
	m[id] = cancel
	s.wsConns[id] = conn
	return func() {
		s.mu.Lock()
		delete(s.wsConns, id)
		if m := s.wsCancels[token]; m != nil {
			delete(m, id)
			if len(m) == 0 {
				delete(s.wsCancels, token)
			}
		}
		s.mu.Unlock()
	}, true
}

// sessionScopedContext derives a cancelable context for an authenticated
// media request and registers its cancel under the caller's session token, so
// revocation tears the in-flight work down.
//
// requireAuth checks the session ONCE, in the router — before the handler
// reads its body, waits for a media slot (up to mediaAcquireWait), and runs an
// outbound fetch. Without this registration a request admitted a moment before
// logout or a password rotation keeps fetching well past the account-recovery
// boundary. Registration re-validates the token under the registry lock, so a
// revocation that already ran its cancel sweep is caught here.
//
// ok=false means the session is gone and the handler must refuse. release
// unregisters and cancels; defer it unconditionally.
func (s *Server) sessionScopedContext(r *http.Request) (ctx context.Context, release func(), ok bool) {
	ctx, cancel := context.WithCancel(r.Context())
	var token string
	if ck, err := r.Cookie(s.cookieName()); err == nil {
		token = ck.Value
	}
	unregister, live := s.registerStreamCancel(token, cancel)
	if !live {
		cancel()
		return nil, nil, false
	}
	return ctx, func() { unregister(); cancel() }, true
}

// registerStreamCancel records an in-flight media stream's cancel func under
// its session token and returns the matching unregister — the stream
// counterpart of registerWSCancel, and like it VALIDATES the token under the
// same lock: a logout/rotation landing between requireAuth and this point has
// already run its cancel sweep, so registering blind would leave the stream
// relaying until the track ends. ok=false means the token is gone/expired and
// the handler must refuse the stream.
func (s *Server) registerStreamCancel(token string, cancel context.CancelFunc) (unregister func(), ok bool) {
	noop := func() {
		// Intentionally empty: registration was refused, so there is nothing
		// to unregister — a no-op lets the caller defer it unconditionally.
	}
	if token == "" {
		return noop, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	expiry, live := s.tokens[token]
	if !live || time.Now().After(expiry) {
		return noop, false
	}
	id := s.streamNextID
	s.streamNextID++
	m := s.streamCancels[token]
	if m == nil {
		m = make(map[uint64]context.CancelFunc)
		s.streamCancels[token] = m
	}
	m[id] = cancel
	return func() {
		s.mu.Lock()
		if m := s.streamCancels[token]; m != nil {
			delete(m, id)
			if len(m) == 0 {
				delete(s.streamCancels, token)
			}
		}
		s.mu.Unlock()
	}, true
}

// deleteTokenLocked removes a session token and collects the cancel funcs of
// its live sockets AND in-flight media streams. EVERY token deletion must go
// through here (logout, rotation, expiry, capacity eviction) — a deletion
// that skips the sweep leaves the token's sockets running until the
// revalidation ticker and its streams running until the track ends. Caller
// holds s.mu and must invoke the returned funcs AFTER releasing it.
func (s *Server) deleteTokenLocked(token string) []context.CancelFunc {
	delete(s.tokens, token)
	return append(s.cancelSocketsLocked(token), s.cancelStreamsLocked(token)...)
}

// cancelStreamsLocked collects the cancel funcs of every in-flight stream on
// `token` and removes them from the registry — same contract as
// cancelSocketsLocked (caller holds s.mu; call the funcs after releasing it).
func (s *Server) cancelStreamsLocked(token string) []context.CancelFunc {
	m := s.streamCancels[token]
	if m == nil {
		return nil
	}
	delete(s.streamCancels, token)
	out := make([]context.CancelFunc, 0, len(m))
	for _, c := range m {
		out = append(out, c)
	}
	return out
}

// cancelSocketsLocked collects the cancel funcs of every live socket on
// `token` and removes them from the registry. Caller holds s.mu; the returned
// funcs must be called AFTER the lock is released (a cancel wakes the socket
// goroutines, which may immediately try to unregister and take s.mu).
func (s *Server) cancelSocketsLocked(token string) []context.CancelFunc {
	m := s.wsCancels[token]
	if m == nil {
		return nil
	}
	delete(s.wsCancels, token)
	out := make([]context.CancelFunc, 0, len(m))
	for _, c := range m {
		out = append(out, c)
	}
	return out
}

// wsWritePump writes the session's outbound envelopes to the socket,
// periodically re-validating the session token (revoking the socket on
// logout/expiry) and closing on a slow consumer. Returns when the
// context is canceled or a write fails. It owns the socket's fate: every
// exit closes the connection, which is what unblocks handleWS's read loop
// (that loop deliberately reads without a cancelable context — see there).
func (s *Server) wsWritePump(ctx context.Context, c *websocket.Conn, sess *hub.Session, token string) {
	defer c.CloseNow() // no-op after a Close below; the backstop for a write error
	revoke := time.NewTicker(time.Duration(sessionRecheckInterval.Load()))
	defer revoke.Stop()
	for {
		select {
		case <-ctx.Done():
			// Shutdown (the server's base context) or the read side ended:
			// say goodbye with a close frame, so a browser sees 1001 (going
			// away) and reconnects on its normal schedule rather than an
			// abnormal 1006. The library's handshake is bounded (5s to write,
			// 5s for the peer's reply, which a live browser sends at once);
			// DrainSessions' force-close after its grace period rides on the
			// same bound for a peer that never answers.
			c.Close(websocket.StatusGoingAway, "shutdown")
			return
		case <-revoke.C:
			if !s.tokenValid(token) {
				c.Close(websocket.StatusPolicyViolation, "session ended")
				return
			}
		case <-sess.Done():
			c.Close(websocket.StatusPolicyViolation, "too slow, reconnect and refetch")
			return
		case queued := <-sess.Outbound():
			// Frames are encoded before queue admission, so the reservation is
			// exact and the write pump never holds a second full-frame copy.
			wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
			err := c.Write(wctx, websocket.MessageText, queued.Data)
			wcancel()
			queued.Release()
			if err != nil {
				return
			}
		}
	}
}

// handleWS upgrades an authenticated request and bridges the connection
// to a hub.Session: one goroutine writes Outbound envelopes to the
// socket, the request goroutine reads client envelopes into Handle.
func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	if !s.admitWS() {
		http.Error(w, "server shutting down", http.StatusServiceUnavailable)
		return
	}
	defer s.wsWG.Done()

	if !s.authed(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	// Same-origin check (host always, scheme when determinable — see sameOrigin).
	// The coder/websocket default (Accept with nil opts) allows an ABSENT Origin,
	// which a browser never sends on a WS handshake, so we require it and run our
	// own check, disabling the library's weaker one below.
	if origin := r.Header.Get("Origin"); origin == "" || !s.sameOrigin(origin, r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	// Register the hub session BEFORE the upgrade: once Accept returns
	// on the wire, the client considers itself subscribed, so events
	// arriving during the handshake must already land in this session's
	// outbound queue rather than being broadcast past it.
	sess := s.hub.NewSession()
	if sess == nil {
		http.Error(w, "too many active sessions", http.StatusServiceUnavailable)
		return
	}
	defer sess.Close()

	// InsecureSkipVerify disables the library's weaker host-only Origin check;
	// we already enforced a stricter scheme+host same-origin check above.
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return // Accept has already written the HTTP error
	}
	defer c.CloseNow()
	// The default read limit (32 KiB) is below the prefs cap, so a valid
	// set_prefs (custom CSS up to MaxPrefsBytes) plus its JSON envelope
	// would be rejected as oversized before reaching the handler. Admit
	// the largest legitimate message with envelope headroom.
	c.SetReadLimit(hub.MaxPrefsBytes + wsEnvelopeHeadroom)

	// The session's token, so the live socket can be revoked when the
	// user logs out or the token expires (auth is otherwise only checked
	// once, at upgrade).
	var token string
	if ck, err := r.Cookie(s.cookieName()); err == nil {
		token = ck.Value
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	// Register so logout/password-rotation revokes this socket immediately;
	// the write pump's ticker remains the expiry backstop. Registration
	// re-validates the token atomically — a logout that landed between the
	// auth check and this point already ran its cancel sweep, so a blind
	// registration would leave this socket alive until the ticker.
	unregister, live := s.registerWSCancel(token, cancel, c)
	if !live {
		c.Close(websocket.StatusPolicyViolation, "session ended")
		return
	}
	defer unregister()

	go func() {
		defer cancel()
		s.wsWritePump(ctx, c, sess, token)
	}()

	// Read WITHOUT the cancelable context: coder/websocket closes the whole
	// socket the instant a Read's context is canceled, which on shutdown
	// tore the connection down under the write pump before it could send a
	// close frame. The pump closes the socket on every exit path (a
	// cancellation included), and that is what ends this loop; handlers
	// still get the cancelable ctx so their store work stops on shutdown.
	readCtx := context.WithoutCancel(ctx)
	for {
		_, data, err := c.Read(readCtx)
		if err != nil {
			return
		}
		var env hub.Envelope
		if err := json.Unmarshal(data, &env); err != nil {
			continue // undecodable frames are ignored, never fatal
		}
		// A session that has ended handles nothing more. Logout and
		// password rotation cancel ctx before they answer; the pump then
		// closes the socket, but a frame can be read in the moment before
		// it does. Dropped, not a return: returning runs CloseNow, which
		// would cut off the pump's close frame.
		if ctx.Err() != nil {
			continue
		}
		sess.Handle(ctx, env)
	}
}
