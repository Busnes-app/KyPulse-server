package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Busnes-app/ky-primitives/health"
	"github.com/Busnes-app/ky-primitives/logging"
	"github.com/Busnes-app/ky-primitives/recoveryclient"
	"github.com/Busnes-app/kypulse-server/internal/auth"
	"github.com/Busnes-app/kypulse-server/internal/config"
	"github.com/Busnes-app/kypulse-server/internal/kyyard"
	"github.com/Busnes-app/kypulse-server/internal/monitor"
	"github.com/Busnes-app/kypulse-server/internal/sso"
	"github.com/Busnes-app/kypulse-server/internal/store"
	"github.com/Busnes-app/kypulse-server/web"
)

var evAuditWriteFailed = logging.DeclareEvent("audit_write_failed", "audit row could not be written", slog.LevelError)

// reasonChainBroken is what /healthz says, degraded, when the audit chain cannot be appended
// to: the stored tail no longer matches its anchor. Monitoring keeps running; every audit
// write fails until it is repaired.
var reasonChainBroken = health.DeclareReason("chain_broken")

// audit records an admin or backup action against the acting user. Details never carry a
// token, a webhook URL or capsule bytes; both text fields are bounded and printable before
// they are stored, since a resource may be an operator-typed URL and details may quote a
// remote body.
func (s *Server) audit(ctx context.Context, userID string, r *http.Request, action, resource, details string) {
	s.auditFrom(ctx, userID, s.requestIP(r), action, resource, details)
}

func (s *Server) auditFrom(ctx context.Context, userID, ip, action, resource, details string) {
	if err := s.store.Audit().LogAudit(ctx, &store.AuditRecord{
		UserID:    userID,
		Action:    action,
		Resource:  recoveryclient.AuditSafe(resource),
		Details:   recoveryclient.AuditSafe(details),
		IPAddress: ip,
	}); err != nil {
		s.lg.Log(ctx, evAuditWriteFailed, logging.Action(action), logging.Err(err))
	}
}

// Refusals are caller-triggered, so their rows are bounded: the first per client, user,
// action and details in a window is written at once; repeats are counted and written as one
// "repeats=N" row after the window closes, on the next refusal. Past refusalCap buckets, new
// keys share one overflow bucket.
const (
	refusalWindow = 10 * time.Minute
	refusalCap    = 512
	refusalSpill  = "overflow"
)

type refusalBucket struct {
	userID, ip, action, details string
	reset                       time.Time
	repeats                     int
}

// auditRefusal records a refused or failed request without letting a flood of them flood
// the audit trail.
func (s *Server) auditRefusal(ctx context.Context, userID string, r *http.Request, action, details string) {
	ip := s.limitIP(r)
	key := ip + "\x00" + userID + "\x00" + action + "\x00" + details
	now := s.refusalNow()
	s.refusalMu.Lock()
	var due []refusalBucket
	for k, b := range s.refusals {
		if now.After(b.reset) {
			if b.repeats > 0 {
				due = append(due, *b)
			}
			delete(s.refusals, k)
		}
	}
	b, seen := s.refusals[key]
	if !seen && len(s.refusals) >= refusalCap {
		key = refusalSpill
		if b, seen = s.refusals[key]; !seen {
			b = &refusalBucket{ip: "*", action: "audit.refusal_overflow", details: "outcome=refused reason=overflow"}
		}
	} else if !seen {
		b = &refusalBucket{userID: userID, ip: ip, action: action, details: details}
	}
	if seen {
		b.repeats++
	} else {
		b.reset = now.Add(refusalWindow)
		s.refusals[key] = b
	}
	s.refusalMu.Unlock()

	for _, d := range due {
		s.auditFrom(ctx, d.userID, d.ip, d.action, "", fmt.Sprintf("%s repeats=%d", d.details, d.repeats))
	}
	if !seen {
		s.audit(ctx, userID, r, action, "", details)
	}
}

// recoveryClient is the KyRecovery client as the handlers use it, narrowed so tests can stand
// in a fake without reaching the network.
type recoveryClient interface {
	ClaimPairing(ctx context.Context, serverURL, pairingCode, serviceName, appName string) (recoveryclient.PairingResult, error)
	recoveryclient.Depositor
}

type Server struct {
	config        *config.Config
	store         store.Store
	sessions      *auth.SessionManager
	kysignon      *sso.KySignOnClient
	oidc          *sso.GenericOIDCClient
	saml          *sso.SAMLServiceProvider
	recovery      recoveryClient
	monitor       *monitor.Service
	kyyard        *kyyard.Service
	lg            *logging.Logger
	mux           *http.ServeMux
	pow           *auth.PoWGuard
	attemptsMu    sync.Mutex
	attempts      map[string]attemptWindow
	accounts      map[string]attemptWindow
	logins        map[string]attemptWindow // login failures per account and client, bounded like attempts
	claimGlobal   attemptWindow
	refusalMu     sync.Mutex
	refusals      map[string]*refusalBucket
	refusalNow    func() time.Time
	ingestMu      sync.Mutex
	ingestWindows map[string]attemptWindow
	ingestNow     func() time.Time
	// detached counts the requests running on a context deliberately separated from their
	// connection. http.Server.Shutdown does not know about them, so runServer waits on this
	// before the store closes.
	detached detachedCounter
	// stopping carries the slow legs of detached work: a backup's database snapshot and
	// upload, and the pairing claim. StopDetached cancels it; a dropped connection does not.
	stopping     context.Context
	stopDetached context.CancelFunc

	// legacyDirectory throttles the retired directory format's log line.
	legacyDirectory legacyDirectoryRefusals
}

// StopDetached aborts the slow legs of every detached handler in flight: a backup's snapshot
// or upload, a pairing claim. cmd/server calls it on SIGTERM so WaitDetached takes seconds.
// The handlers' own writes (key pin, receipt, audit row) still finish, and an aborted deposit
// is due again on the next start.
func (s *Server) StopDetached() { s.stopDetached() }

// detachedCounter is a WaitGroup that tolerates a registration arriving while the wait is
// already running. sync.WaitGroup panics on an Add from zero concurrent with Wait, and there is
// no barrier that rules that out here: Shutdown returns when its own timeout expires, with
// requests still in flight, so a second admin request can register just as the first finishes
// and drops the count to zero. A counter under a condition variable has no such rule.
type detachedCounter struct {
	once sync.Once
	mu   sync.Mutex
	cond *sync.Cond
	n    int
}

// signal builds the condition variable on first use, so the zero value of Server works.
func (d *detachedCounter) signal() *sync.Cond {
	d.once.Do(func() { d.cond = sync.NewCond(&d.mu) })
	return d.cond
}

func (d *detachedCounter) add() {
	c := d.signal()
	c.L.Lock()
	d.n++
	c.L.Unlock()
}

func (d *detachedCounter) done() {
	c := d.signal()
	c.L.Lock()
	d.n--
	c.L.Unlock()
	c.Broadcast()
}

// tracked counts a request as detached for as long as h runs. It wraps the auth middleware
// rather than the handler: requireAdmin authenticates against the store before the handler is
// reached, ReadTimeout (15s) outlasts cmd/server's shutdownTimeout (5s), and a SIGTERM landing
// during that lookup would otherwise leave the counter at zero, WaitDetached returning and the
// store closing under a request about to pin a key.
//
// The window before ServeHTTP is entered -- while net/http is still reading the request line
// and headers -- cannot be covered by any counter: there is no handler goroutine to register
// yet. Shutdown's own drain is all that covers it, which is why shutdownTimeout is spent first.
func (s *Server) tracked(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.detached.add()
		defer s.detached.done()
		h(w, r)
	}
}

// WaitDetached blocks until every request that detached from its connection has finished. It is
// called after http.Server.Shutdown and before the store is closed: pairing, the key pin and a
// deposit all keep writing after their connection is gone, and a closed store under them leaves
// a key pinned on disk with no row recording it.
func (s *Server) WaitDetached() {
	c := s.detached.signal()
	c.L.Lock()
	defer c.L.Unlock()
	for s.detached.n > 0 {
		c.Wait()
	}
}

type attemptWindow struct {
	count int
	reset time.Time
}

// attemptsCap bounds the limiter map. Unauthenticated callers influence the keys, so the map
// is itself attack surface. At the cap we evict, never refuse: refusing every unknown key
// would let one caller fill the map and lock every new client out of login.
//
// The trade-off: memory is bounded, but an attacker who fills the map shortens other clients'
// windows, since an evicted counter starts again from zero. That weakens throttling while the
// attack runs; it never locks anyone out, which is the failure mode worth avoiding.
//
// Eviction is deliberately blind to how much of a window is left. Picking the entry nearest to
// expiry would always sacrifice the shortest windows first, so a caller minting keys with a
// long window could keep the one-minute login counter from ever reaching its limit. Every key
// is therefore equally likely to go. The real defence is that no key carries caller-supplied
// bytes, so filling the map costs an attacker one slot per IP.
const attemptsCap = 10000

func NewServer(cfg *config.Config, st store.Store, lg *logging.Logger, mon *monitor.Service, yard *kyyard.Service) *Server {
	sessions := auth.NewSessionManager(st, cfg.Security)
	kysignon := sso.NewKySignOnClient(cfg.SSO)
	oidc := sso.NewGenericOIDCClient(cfg.SSO, st)
	saml := sso.NewSAMLServiceProvider(cfg.SSO.SAMLEntityID, cfg.Server.AppURL+"/saml/acs")
	recovery := recoveryclient.NewClient(recoveryclient.Options{AllowPrivate: cfg.Backup.AllowPrivateRecovery})

	s := &Server{
		config:        cfg,
		store:         st,
		sessions:      sessions,
		kysignon:      kysignon,
		oidc:          oidc,
		saml:          saml,
		recovery:      recovery,
		monitor:       mon,
		kyyard:        yard,
		lg:            lg,
		mux:           http.NewServeMux(),
		pow:           auth.NewPoWGuard(),
		attempts:      make(map[string]attemptWindow),
		accounts:      make(map[string]attemptWindow),
		logins:        make(map[string]attemptWindow),
		refusals:      make(map[string]*refusalBucket),
		refusalNow:    time.Now,
		ingestWindows: make(map[string]attemptWindow),
		ingestNow:     time.Now,
	}

	s.stopping, s.stopDetached = context.WithCancel(context.Background())
	s.routes()
	return s
}

func (s *Server) allowAttempt(key string, limit int, window time.Duration) bool {
	now := time.Now()
	s.attemptsMu.Lock()
	defer s.attemptsMu.Unlock()
	if _, known := s.attempts[key]; !known && len(s.attempts) >= attemptsCap {
		makeRoom(s.attempts, now)
	}
	entry := bumpWindow(s.attempts[key], now, window)
	s.attempts[key] = entry
	return entry.count <= limit
}

// allowAccount is allowAttempt for keys naming an existing account. They live apart from the
// IP map, bounded by the user table and never evicted, so filling that map cannot reset them.
func (s *Server) allowAccount(key string, limit int, window time.Duration) bool {
	now := time.Now()
	s.attemptsMu.Lock()
	defer s.attemptsMu.Unlock()
	for k, w := range s.accounts {
		if now.After(w.reset) {
			delete(s.accounts, k)
		}
	}
	entry := bumpWindow(s.accounts[key], now, window)
	s.accounts[key] = entry
	return entry.count <= limit
}

// makeRoom frees a slot for a new key in m: it drops every expired window, and if the map is
// still full it drops one live entry chosen at random, never the one nearest expiry. Caller
// holds attemptsMu. The scan is O(attemptsCap) and only runs for a new key while the map is
// full; 10 000 entries is microseconds.
func makeRoom(m map[string]attemptWindow, now time.Time) {
	for candidate, w := range m {
		if now.After(w.reset) {
			delete(m, candidate)
		}
	}
	if len(m) >= attemptsCap {
		// Go randomises map iteration, so the first entry is an unbiased victim.
		for candidate := range m {
			delete(m, candidate)
			break
		}
	}
}

// loginOpen reports whether this account and client have wrong passwords left in the window,
// without spending one.
func (s *Server) loginOpen(key string, limit int) bool {
	s.attemptsMu.Lock()
	defer s.attemptsMu.Unlock()
	w, ok := s.logins[key]
	return !ok || time.Now().After(w.reset) || w.count < limit
}

// spendLogin records a wrong password for an account and client. The keys carry the caller's
// address, so the map is bounded like attempts: evicting a live window only gives that one
// address a fresh ten guesses, which a new address would give it anyway. It has its own map so
// filling the IP limiter cannot evict it.
func (s *Server) spendLogin(key string, window time.Duration) {
	now := time.Now()
	s.attemptsMu.Lock()
	defer s.attemptsMu.Unlock()
	if _, known := s.logins[key]; !known && len(s.logins) >= attemptsCap {
		makeRoom(s.logins, now)
	}
	s.logins[key] = bumpWindow(s.logins[key], now, window)
}

func bumpWindow(entry attemptWindow, now time.Time, window time.Duration) attemptWindow {
	if now.After(entry.reset) {
		entry = attemptWindow{reset: now.Add(window)}
	}
	entry.count++
	return entry
}

// requestIP is the limiter's key for unauthenticated routes. It resolves to the same address
// a session is bound to, and honours X-Forwarded-For only from a configured trusted proxy:
// keying on a caller-supplied header would make every limit here bypassable.
func (s *Server) requestIP(r *http.Request) string {
	return auth.ClientIP(r, s.config.Security.TrustedProxies)
}

// limitIP is requestIP as a limiter key: an IPv6 client is keyed by its /64, since one host
// routinely holds the whole prefix.
func (s *Server) limitIP(r *http.Request) string {
	ip := s.requestIP(r)
	if addr, err := netip.ParseAddr(ip); err == nil && addr.Is6() {
		return netip.PrefixFrom(addr.WithZone(""), 64).Masked().String()
	}
	return ip
}

// allowClaim checks the client first and counts only requests it admits toward the global
// budget, so one client cannot spend everyone's pairing attempts.
func (s *Server) allowClaim(ip string) bool {
	if !s.allowAttempt("log-claim:"+ip, 5, time.Minute) {
		return false
	}
	s.attemptsMu.Lock()
	defer s.attemptsMu.Unlock()
	s.claimGlobal = bumpWindow(s.claimGlobal, time.Now(), time.Minute)
	return s.claimGlobal.count <= 30
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /api/installer/network", func(w http.ResponseWriter, r *http.Request) {
		ip, trusted, scheme := auth.RequestNetwork(r, s.config.Security.TrustedProxies)
		w.Header().Set("Cache-Control", "no-store")
		s.writeJSON(w, 200, map[string]any{"clientIp": ip, "proxyHeadersTrusted": trusted, "scheme": scheme})
	})
	// Liveness for monitors and readiness probes; public and cached by the lib. Two checks:
	// the database answers (down if not), and the audit chain can take the next record
	// (degraded if not: the server still serves, but audited actions fail).
	s.mux.Handle("GET /healthz", health.Handler("kypulse", s.lg,
		health.Check{Name: "database", Run: s.store.Ping},
		health.Check{Name: "audit", Run: func(ctx context.Context) error {
			if err := s.store.Audit().Ready(ctx); err != nil {
				return health.Degrade(reasonChainBroken)
			}
			return nil
		}},
	))

	// Auth
	s.mux.HandleFunc("/api/auth/pow-challenge", s.handlePoWChallenge)
	s.mux.HandleFunc("/api/auth/login", s.handleLogin)
	s.mux.HandleFunc("/api/auth/logout", s.handleLogout)
	s.mux.HandleFunc("/api/auth/me", s.handleMe)
	s.mux.HandleFunc("/api/auth/change-password", s.handleChangePassword)

	// SSO
	s.mux.HandleFunc("/api/sso/kysignon/login", s.handleKySignOnLogin)
	s.mux.HandleFunc("/api/sso/kysignon/callback", s.handleKySignOnCallback)
	s.mux.HandleFunc("/api/sso/kysignon/sync", s.handleKySignOnSyncWebhook)
	s.mux.HandleFunc("POST /api/sso/kysignon/backchannel-logout", s.handleKySignOnBackchannelLogout)
	s.mux.HandleFunc("/api/installer/directory", s.handleInstallerDirectory)
	s.mux.HandleFunc("/saml/metadata", s.handleSAMLMetadata)

	// Feature 0 KyBackup & Restore Drills. Capsules carry site data and keys: admins only.
	// Method patterns: only the declared method reaches a handler. Export is a POST so the
	// CSRF check covers a download that carries the whole instance.
	s.mux.HandleFunc("POST /api/backup/drill", s.requireAdmin(s.handleBackupDrill))
	s.mux.HandleFunc("POST /api/backup/export-capsule", s.requireAdmin(s.handleExportCapsule))
	s.mux.HandleFunc("POST /api/backup/pair-remote", s.tracked(s.requireAdmin(s.handlePairRemoteRecovery)))
	s.mux.HandleFunc("POST /api/backup/deposit", s.tracked(s.requireAdmin(s.handleRunBackup)))
	s.mux.HandleFunc("DELETE /api/backup/pairing", s.requireAdmin(s.handleUnpair))
	s.mux.HandleFunc("POST /api/backup/pin-key", s.tracked(s.requireAdmin(s.handlePinKey)))
	s.mux.HandleFunc("PUT /api/backup/schedule", s.requireAdmin(s.handleSetSchedule))
	s.mux.HandleFunc("GET /api/backup/status", s.requireAdmin(s.handleBackupStatus))

	// Settings & Theme. The read endpoint tiers its own payload by role.
	s.mux.HandleFunc("/api/settings", s.handleGetSettings)
	s.mux.HandleFunc("/api/settings/theme", s.requireAdmin(s.handleSetTheme))

	// Monitoring. Reads are for any session (viewers see status and alerts); writes and the
	// webhook are admin-only. The webhook token is write-only end to end.
	s.mux.HandleFunc("GET /api/status", s.requireSession(s.handleStatus))
	s.mux.HandleFunc("GET /api/targets", s.requireSession(s.handleListTargets))
	s.mux.HandleFunc("GET /api/targets/{id}", s.requireSession(s.handleGetTarget))
	s.mux.HandleFunc("POST /api/targets", s.requireAdmin(s.handleCreateTarget))
	s.mux.HandleFunc("PUT /api/targets/{id}", s.requireAdmin(s.handleUpdateTarget))
	s.mux.HandleFunc("DELETE /api/targets/{id}", s.requireAdmin(s.handleDeleteTarget))
	s.mux.HandleFunc("POST /api/targets/{id}/silence", s.requireAdmin(s.handleSilence))
	s.mux.HandleFunc("GET /api/certificates", s.requireSession(s.handleListCertificates))
	s.mux.HandleFunc("PUT /api/certificates/thresholds", s.requireAdmin(s.handleSetCertThresholds))
	s.mux.HandleFunc("GET /api/alerts", s.requireSession(s.handleListAlerts))
	s.mux.HandleFunc("GET /api/alerts/webhook", s.requireAdmin(s.handleGetWebhook))
	s.mux.HandleFunc("PUT /api/alerts/webhook", s.requireAdmin(s.handleSetWebhook))
	s.mux.HandleFunc("DELETE /api/alerts/webhook", s.requireAdmin(s.handleDeleteWebhook))
	s.mux.HandleFunc("POST /api/alerts/webhook/test", s.tracked(s.requireAdmin(s.handleTestWebhook)))
	s.mux.HandleFunc("GET /api/alerts/kypost", s.requireAdmin(s.handleGetKyPostMail))
	s.mux.HandleFunc("PUT /api/alerts/kypost", s.requireAdmin(s.handleSetKyPostMail))
	s.mux.HandleFunc("DELETE /api/alerts/kypost", s.requireAdmin(s.handleDeleteKyPostMail))
	s.mux.HandleFunc("POST /api/alerts/kypost/test", s.tracked(s.requireAdmin(s.handleTestKyPostMail)))

	// KyYard: any session reads the pairing status (the alert bar shows stale); pairing,
	// unpairing and container suggestions (they prefill the admin's add form) are admin-only.
	s.mux.HandleFunc("GET /api/kyyard", s.requireSession(s.handleKyYardStatus))
	s.mux.HandleFunc("POST /api/kyyard/pair", s.tracked(s.requireAdmin(s.handleKyYardPair)))
	s.mux.HandleFunc("DELETE /api/kyyard", s.requireAdmin(s.handleKyYardUnpair))
	s.mux.HandleFunc("GET /api/kyyard/containers", s.requireAdmin(s.handleKyYardContainers))
	s.mux.HandleFunc("POST /api/log-sources/pairing", s.requireAdmin(s.handleCreateLogPairing))
	s.mux.HandleFunc("POST /api/log-sources/claim", s.handleClaimLogSource)
	s.mux.HandleFunc("GET /api/log-sources", s.requireAdmin(s.handleListLogSources))
	s.mux.HandleFunc("DELETE /api/log-sources/{id}", s.requireAdmin(s.handleRevokeLogSource))
	s.mux.HandleFunc("POST /api/ingest/logs", s.handleIngestLogs)
	s.mux.HandleFunc("OPTIONS /api/ingest/logs", s.handleIngestCapabilities)
	s.mux.HandleFunc("GET /api/logs", s.requireAdmin(s.handleListLogs))
	s.mux.HandleFunc("GET /api/activity", s.requireAdmin(s.handleListActivity))

	// Embedded React PWA Frontend
	s.mux.Handle("/", web.Handler())
}

// requireAdmin rejects requests without a valid session, or with a non-admin one.
func (s *Server) requireAdmin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, _, err := s.sessions.AuthenticateRequest(r)
		if err != nil {
			if action := adminLogAuditAction(r); action != "" && (auth.SignedOut(err) || errors.Is(err, auth.ErrPasswordChangeRequired)) {
				s.auditRefusal(r.Context(), "", r, action, "outcome=refused reason=authentication")
			}
			s.writeAuthError(w, err)
			return
		}
		if user.Role != "admin" {
			if action := adminLogAuditAction(r); action != "" {
				s.auditRefusal(r.Context(), user.ID, r, action, "outcome=refused reason=role")
			}
			s.writeError(w, http.StatusForbidden, "Administrator role required")
			return
		}
		h(w, withSessionUser(r, user))
	}
}

// requireSession admits any signed-in user: viewers read status, targets and alerts.
func (s *Server) requireSession(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, _, err := s.sessions.AuthenticateRequest(r)
		if err != nil {
			s.writeAuthError(w, err)
			return
		}
		h(w, withSessionUser(r, user))
	}
}

type sessionUserKey struct{}

func withSessionUser(r *http.Request, user *store.User) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), sessionUserKey{}, user))
}

// writeAuthError answers a failed AuthenticateRequest: 403 for a session that must change its
// password first, 401 for no valid session, and 503 when the store cannot answer, which is
// never read as signed out.
func (s *Server) writeAuthError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, auth.ErrPasswordChangeRequired):
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Change your password before continuing", "code": "password_change_required"})
	case auth.SignedOut(err):
		s.writeError(w, http.StatusUnauthorized, "Authentication required")
	default:
		s.writeUnavailable(w, err)
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		w.Header().Set("Cache-Control", "no-store")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'")
	if s.config.Security.CookieSecure {
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
	}

	origin := r.Header.Get("Origin")
	if origin != "" && sameOrigin(origin, s.config.Server.AppURL) {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Access-Control-Allow-Credentials", "true")
		w.Header().Set("Vary", "Origin")
	}
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-CSRF-Token, X-KySignOn-Signature")

	if r.Method == http.MethodOptions {
		if origin != "" && !sameOrigin(origin, s.config.Server.AppURL) {
			http.Error(w, "Origin not allowed", http.StatusForbidden)
			return
		}
		if r.URL.Path == "/api/ingest/logs" && origin == "" && r.Header.Get("Access-Control-Request-Method") == "" {
			s.mux.ServeHTTP(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
		return
	}

	if isUnsafeMethod(r.Method) && hasSessionCookie(r) && !csrfExempt(r.URL.Path) && !auth.ValidateCSRF(r) {
		if action := adminLogAuditAction(r); action != "" {
			s.auditRefusal(r.Context(), s.actorID(r), r, action, "outcome=refused reason=csrf")
		}
		s.writeError(w, http.StatusForbidden, "Invalid CSRF token")
		return
	}
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	}

	s.mux.ServeHTTP(w, r)
}

func isUnsafeMethod(method string) bool {
	return method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions
}

func hasSessionCookie(r *http.Request) bool {
	cookie, err := r.Cookie(auth.SessionCookieName)
	return err == nil && cookie.Value != ""
}

// csrfExempt lists exact paths, never a prefix: the pre-session login (which holds no session
// yet and requires a JSON body) and the token- or signature-authenticated machine routes.
func csrfExempt(path string) bool {
	switch path {
	case "/api/auth/login",
		"/api/sso/kysignon/sync", "/api/installer/directory", "/api/ingest/logs":
		return true
	}
	return false
}

// isJSON reports a JSON request body. Cross-site HTML forms can only send simple content
// types, so requiring this keeps them off routes the CSRF check does not cover.
func isJSON(r *http.Request) bool {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && media == "application/json"
}

func sameOrigin(origin, appURL string) bool {
	a, err := url.Parse(appURL)
	if err != nil || a.Scheme == "" || a.Host == "" {
		return false
	}
	o, err := url.Parse(origin)
	return err == nil && o.Scheme == a.Scheme && o.Host == a.Host
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func (s *Server) writeError(w http.ResponseWriter, status int, message string) {
	s.writeJSON(w, status, map[string]string{"error": message})
}

var evStoreUnavailable = logging.DeclareEvent("store_unavailable", "request refused: the store did not answer", slog.LevelWarn)

// writeUnavailable answers a request the store could not serve; the client keeps its session.
func (s *Server) writeUnavailable(w http.ResponseWriter, err error) {
	s.lg.Log(context.Background(), evStoreUnavailable, logging.Err(err))
	w.Header().Set("Retry-After", "5")
	s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "KyPulse is temporarily unavailable; try again", "code": "unavailable"})
}
