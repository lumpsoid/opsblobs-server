// Package web serves the account UI: register, log in, and mint/revoke the
// Bearer API tokens that devices use against the sync endpoints.
package web

import (
	"embed"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/lumpsoid/obsidian-sync-server/internal/config"
	"github.com/lumpsoid/obsidian-sync-server/internal/domain"
)

//go:embed templates/*.html
var templatesFS embed.FS

const sessionCookie = "vsync_session"

// Deps are the narrow ports the account UI needs (contract §5). The concrete
// store satisfies all of them; New lists exactly the capabilities this feature
// uses.
type Deps struct {
	Accounts    domain.AccountRegistrar
	Auth        domain.PasswordAuthenticator
	Sessions    domain.SessionStore
	Tokens      domain.TokenAdmin
	Vaults      domain.VaultLister
	AdminVaults domain.AdminVaultLister
	AdminDelete domain.AdminVaultDeleter
	// LoginAttempts / RegisterAttempts are separate throttle instances (spec
	// P2) — separate because they're configured with different windows and
	// must never share a key namespace with each other.
	LoginAttempts    domain.LoginAttemptTracker
	RegisterAttempts domain.LoginAttemptTracker
}

// Web holds the dependencies for the account UI.
type Web struct {
	Cfg *config.Config
	Log *slog.Logger

	accounts    domain.AccountRegistrar
	auth        domain.PasswordAuthenticator
	sessions    domain.SessionStore
	tokens      domain.TokenAdmin
	vaults      domain.VaultLister
	adminVaults domain.AdminVaultLister
	adminDelete domain.AdminVaultDeleter

	loginAttempts    domain.LoginAttemptTracker
	registerAttempts domain.LoginAttemptTracker

	tpl map[string]*template.Template
}

// New parses the templates and returns a ready Web handler.
func New(deps Deps, cfg *config.Config, log *slog.Logger) (*Web, error) {
	funcs := template.FuncMap{
		"fmtTime":         func(t time.Time) string { return t.Format("2006-01-02 15:04") },
		"fmtBytes":        humanBytes,
		"pctOf":           pctOf,
		"storageGradient": storageGradient,
	}
	pages := []string{"login", "register", "dashboard", "admin"}
	tpl := make(map[string]*template.Template, len(pages))
	for _, p := range pages {
		t, err := template.New("layout").Funcs(funcs).ParseFS(templatesFS,
			"templates/layout.html", "templates/"+p+".html")
		if err != nil {
			return nil, fmt.Errorf("parse %s template: %w", p, err)
		}
		tpl[p] = t
	}
	return &Web{
		Cfg: cfg, Log: log, tpl: tpl,
		accounts: deps.Accounts, auth: deps.Auth, sessions: deps.Sessions,
		tokens: deps.Tokens, vaults: deps.Vaults, adminVaults: deps.AdminVaults,
		adminDelete:      deps.AdminDelete,
		loginAttempts:    deps.LoginAttempts,
		registerAttempts: deps.RegisterAttempts,
	}, nil
}

// Register wires the web routes onto mux.
func (web *Web) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /", web.handleIndex)
	mux.HandleFunc("GET /login", web.handleLoginForm)
	mux.HandleFunc("POST /login", web.handleLogin)
	mux.HandleFunc("GET /register", web.handleRegisterForm)
	mux.HandleFunc("POST /register", web.handleRegister)
	mux.HandleFunc("POST /logout", web.handleLogout)
	mux.HandleFunc("GET /dashboard", web.handleDashboard)
	mux.HandleFunc("GET /admin", web.handleAdmin)
	mux.HandleFunc("POST /admin/vaults/delete", web.handleDeleteVault)
	mux.HandleFunc("POST /tokens", web.handleCreateToken)
	mux.HandleFunc("POST /tokens/delete", web.handleDeleteToken)
}

// ── View model ────────────────────────────────────────────────────────────────

type view struct {
	Title             string
	User              *domain.User
	Flash             string
	FlashKind         string // "ok" | "err"
	AllowRegistration bool
	// dashboard fields
	Tokens   []domain.APIToken
	Vaults   []domain.VaultInfo
	NewToken string
	// admin fields
	AdminVaults    []domain.AdminVaultInfo
	StorageByOwner []domain.OwnerStorageSummary
	TotalBlobBytes int64
}

func (web *Web) render(w http.ResponseWriter, page string, v view) {
	web.renderStatus(w, page, http.StatusOK, v)
}

// renderStatus is render with an explicit status code, for responses (like a
// throttled login) that need something other than a plain 200.
func (web *Web) renderStatus(w http.ResponseWriter, page string, status int, v view) {
	v.AllowRegistration = web.Cfg.AllowRegistration
	t, ok := web.tpl[page]
	if !ok {
		http.Error(w, "template not found", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := t.ExecuteTemplate(w, "layout", v); err != nil && web.Log != nil {
		web.Log.Error("render template", "page", page, "err", err)
	}
}

// ── Session helpers ───────────────────────────────────────────────────────────

func (web *Web) currentUser(r *http.Request) *domain.User {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil
	}
	// Orchestrate: fetch the session (plumbing), ask the domain whether it is
	// still live (decision), and only then clean up an expired one (effect).
	// Expiry-driven deletion is an explicit step, never a hidden side effect of
	// the read.
	sess, err := web.sessions.FindSession(r.Context(), c.Value)
	if err != nil || sess == nil {
		return nil
	}
	if sess.IsExpired(time.Now()) {
		_ = web.sessions.DeleteSession(r.Context(), c.Value)
		return nil
	}
	return &sess.User
}

func (web *Web) setSession(w http.ResponseWriter, r *http.Request, userID int64) error {
	raw, err := web.sessions.CreateSession(r.Context(), userID, web.Cfg.SessionTTL)
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    raw,
		Path:     "/",
		HttpOnly: true,
		Secure:   web.Cfg.CookieSecure,
		SameSite: http.SameSiteLaxMode,
		Expires:  time.Now().Add(web.Cfg.SessionTTL),
	})
	return nil
}

func (web *Web) clearSession(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		_ = web.sessions.DeleteSession(r.Context(), c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1})
}

// clientIP resolves the address used to key the login/register throttles.
// When trustProxy is false (the default), it uses the raw socket address —
// correct when the reverse proxy connects directly and Go sees its own
// address. When true, it trusts the first entry of X-Forwarded-For instead;
// this must only be enabled behind an operator-controlled reverse proxy that
// sets the header itself (config.Config.TrustProxyHeaders) — a raw internet
// client could otherwise spoof it to frame another IP or dodge the per-IP
// limit entirely.
func clientIP(r *http.Request, trustProxy bool) string {
	if trustProxy {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			first := xff
			if i := strings.IndexByte(xff, ','); i >= 0 {
				first = xff[:i]
			}
			return strings.TrimSpace(first)
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// ── Handlers ──────────────────────────────────────────────────────────────────

func (web *Web) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if web.currentUser(r) != nil {
		http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (web *Web) handleLoginForm(w http.ResponseWriter, r *http.Request) {
	if web.currentUser(r) != nil {
		http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
		return
	}
	web.render(w, "login", view{Title: "Log in"})
}

// deniedLoginFlash is shown for a bad password, an unknown username, and a
// throttled attempt alike — the response must never reveal which of the
// three actually happened (that distinction is itself enumeration surface).
const deniedLoginFlash = "Invalid username or password."

func (web *Web) handleLogin(w http.ResponseWriter, r *http.Request) {
	username := r.FormValue("username")
	usernameKey := "user:" + username
	ipKey := "ip:" + clientIP(r, web.Cfg.TrustProxyHeaders)
	bounds := domain.LoginThrottleBounds{MaxAttempts: web.Cfg.LoginMaxAttempts, Window: web.Cfg.LoginWindow}

	// Fetch → decide → effect (contract §3): check both throttle keys before
	// ever calling Authenticate. Whichever key trips, the response is
	// identical to a bad-credentials response — same flash text, same 429
	// treated no differently in the body — so a client can't learn which key
	// (or whether it was the throttle at all) blocked it.
	usernameBlocked := domain.DecideLoginAttempt(web.loginAttempts.Failures(usernameKey), bounds) != nil
	ipBlocked := domain.DecideLoginAttempt(web.loginAttempts.Failures(ipKey), bounds) != nil
	if usernameBlocked || ipBlocked {
		web.renderStatus(w, "login", http.StatusTooManyRequests, view{Title: "Log in", Flash: deniedLoginFlash, FlashKind: "err"})
		return
	}

	user, err := web.auth.Authenticate(r.Context(), username, r.FormValue("password"))
	if err != nil {
		web.loginAttempts.RecordFailure(usernameKey)
		web.loginAttempts.RecordFailure(ipKey)
		web.render(w, "login", view{Title: "Log in", Flash: deniedLoginFlash, FlashKind: "err"})
		return
	}
	web.loginAttempts.Reset(usernameKey)
	web.loginAttempts.Reset(ipKey)
	if err := web.setSession(w, r, user.ID); err != nil {
		web.render(w, "login", view{Title: "Log in", Flash: "Could not start session.", FlashKind: "err"})
		return
	}
	http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
}

func (web *Web) handleRegisterForm(w http.ResponseWriter, r *http.Request) {
	if !web.Cfg.AllowRegistration {
		web.render(w, "login", view{Title: "Log in", Flash: "Registration is disabled on this server.", FlashKind: "err"})
		return
	}
	web.render(w, "register", view{Title: "Register"})
}

func (web *Web) handleRegister(w http.ResponseWriter, r *http.Request) {
	if !web.Cfg.AllowRegistration {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}

	// IP-only throttle against automated account-creation spam — there's no
	// account yet to key on by username. A blunter cap than login's, and
	// checked before any input validation so a spam script can't dodge it by
	// varying the form fields.
	ipKey := "ip:" + clientIP(r, web.Cfg.TrustProxyHeaders)
	bounds := domain.LoginThrottleBounds{MaxAttempts: web.Cfg.RegisterMaxAttempts, Window: web.Cfg.RegisterWindow}
	if domain.DecideLoginAttempt(web.registerAttempts.Failures(ipKey), bounds) != nil {
		web.renderStatus(w, "register", http.StatusTooManyRequests, view{Title: "Register", Flash: "Could not create account.", FlashKind: "err"})
		return
	}

	username, err := domain.NewUsername(r.FormValue("username"))
	if err != nil {
		web.registerAttempts.RecordFailure(ipKey)
		web.render(w, "register", view{Title: "Register", Flash: "Username is required.", FlashKind: "err"})
		return
	}
	password, err := domain.NewPassword(r.FormValue("password"))
	if err != nil {
		web.registerAttempts.RecordFailure(ipKey)
		msg := fmt.Sprintf("Password must be at least %d characters.", domain.MinPasswordLen)
		web.render(w, "register", view{Title: "Register", Flash: msg, FlashKind: "err"})
		return
	}
	user, err := web.accounts.CreateUser(r.Context(), username, password)
	if err != nil {
		web.registerAttempts.RecordFailure(ipKey)
		msg := "Could not create account."
		if errors.Is(err, domain.ErrUserExists) {
			msg = "That username is taken."
		}
		web.render(w, "register", view{Title: "Register", Flash: msg, FlashKind: "err"})
		return
	}
	web.registerAttempts.Reset(ipKey)
	if err := web.setSession(w, r, user.ID); err != nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
}

func (web *Web) handleLogout(w http.ResponseWriter, r *http.Request) {
	web.clearSession(w, r)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (web *Web) handleDashboard(w http.ResponseWriter, r *http.Request) {
	user := web.currentUser(r)
	if user == nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	web.renderDashboard(w, r, user, "")
}

func (web *Web) handleAdmin(w http.ResponseWriter, r *http.Request) {
	user := web.currentUser(r)
	if user == nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	// Admin is the only gate here. A non-admin gets the same 404 as an unknown
	// path, so the panel's existence isn't advertised to ordinary accounts.
	if !user.IsAdmin {
		http.NotFound(w, r)
		return
	}
	vaults, err := web.adminVaults.ListAllVaults(r.Context())
	if err != nil && web.Log != nil {
		web.Log.Error("admin list vaults", "err", err)
	}
	byOwner, totalBytes := domain.SummarizeStorageByOwner(vaults)
	web.render(w, "admin", view{
		Title: "Admin", User: user, AdminVaults: vaults,
		StorageByOwner: byOwner, TotalBlobBytes: totalBytes,
	})
}

// handleDeleteVault erases a vault and all its server-side data. It is gated the
// same way as the admin panel: a non-admin (or logged-out) request gets the same
// 404 that hides the panel's existence, never a redirect that would confirm it.
func (web *Web) handleDeleteVault(w http.ResponseWriter, r *http.Request) {
	user := web.currentUser(r)
	if user == nil {
		http.NotFound(w, r)
		return
	}
	if !user.IsAdmin {
		http.NotFound(w, r)
		return
	}
	vaultID := r.FormValue("vault_id")
	if vaultID != "" {
		if err := web.adminDelete.DeleteVault(r.Context(), vaultID); err != nil && web.Log != nil {
			web.Log.Error("admin delete vault", "vault", vaultID, "err", err)
		}
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (web *Web) renderDashboard(w http.ResponseWriter, r *http.Request, user *domain.User, newToken string) {
	tokens, err := web.tokens.ListAPITokens(r.Context(), user.ID)
	if err != nil && web.Log != nil {
		web.Log.Error("list tokens", "err", err)
	}
	vaults, err := web.vaults.ListVaults(r.Context(), user.ID)
	if err != nil && web.Log != nil {
		web.Log.Error("list vaults", "err", err)
	}
	web.render(w, "dashboard", view{
		Title: "Dashboard", User: user, Tokens: tokens, Vaults: vaults, NewToken: newToken,
	})
}

func (web *Web) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	user := web.currentUser(r)
	if user == nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	plaintext, err := web.tokens.CreateAPIToken(r.Context(), user.ID, domain.NewTokenName(r.FormValue("name")))
	if err != nil {
		web.renderDashboard(w, r, user, "")
		return
	}
	web.renderDashboard(w, r, user, plaintext)
}

func (web *Web) handleDeleteToken(w http.ResponseWriter, r *http.Request) {
	user := web.currentUser(r)
	if user == nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	if id, err := strconv.ParseInt(r.FormValue("id"), 10, 64); err == nil {
		_ = web.tokens.DeleteAPIToken(r.Context(), user.ID, id)
	}
	http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return strconv.FormatInt(n, 10) + " B"
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// storagePalette cycles a small fixed set of colors across owners in the
// storage-by-owner donut chart. Presentation only, not a business decision.
var storagePalette = []string{
	"#4f7cff", "#2a9d8f", "#e76f51", "#f4a261",
	"#9b5de5", "#00b4d8", "#ef476f", "#ffd166",
}

// pctOf returns what percentage part is of total, or 0 if total is 0.
func pctOf(part, total int64) float64 {
	if total <= 0 {
		return 0
	}
	return 100 * float64(part) / float64(total)
}

// storageGradient renders a CSS conic-gradient() value with one color stop
// per owner, proportional to their share of total. It returns template.CSS
// (rather than a plain string) because the value is entirely server-built
// from numeric data, not user input, and html/template's default CSS-value
// escaping would otherwise mangle the conic-gradient(...) function syntax.
func storageGradient(byOwner []domain.OwnerStorageSummary, total int64) template.CSS {
	if total <= 0 || len(byOwner) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("conic-gradient(")
	var cum float64
	for i, o := range byOwner {
		start := cum
		cum += pctOf(o.BlobBytes, total)
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%s %.4f%% %.4f%%", storagePalette[i%len(storagePalette)], start, cum)
	}
	b.WriteString(")")
	return template.CSS(b.String())
}
