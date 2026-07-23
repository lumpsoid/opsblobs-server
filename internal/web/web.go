// Package web serves the account UI: register, log in, and mint/revoke the
// Bearer API tokens that devices use against the sync endpoints.
package web

import (
	"embed"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"strconv"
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

	tpl map[string]*template.Template
}

// New parses the templates and returns a ready Web handler.
func New(deps Deps, cfg *config.Config, log *slog.Logger) (*Web, error) {
	funcs := template.FuncMap{
		"fmtTime":  func(t time.Time) string { return t.Format("2006-01-02 15:04") },
		"fmtBytes": humanBytes,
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
		adminDelete: deps.AdminDelete,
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
	AdminVaults []domain.AdminVaultInfo
}

func (web *Web) render(w http.ResponseWriter, page string, v view) {
	v.AllowRegistration = web.Cfg.AllowRegistration
	t, ok := web.tpl[page]
	if !ok {
		http.Error(w, "template not found", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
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

func (web *Web) handleLogin(w http.ResponseWriter, r *http.Request) {
	user, err := web.auth.Authenticate(r.Context(), r.FormValue("username"), r.FormValue("password"))
	if err != nil {
		web.render(w, "login", view{Title: "Log in", Flash: "Invalid username or password.", FlashKind: "err"})
		return
	}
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
	username, err := domain.NewUsername(r.FormValue("username"))
	if err != nil {
		web.render(w, "register", view{Title: "Register", Flash: "Username is required.", FlashKind: "err"})
		return
	}
	password, err := domain.NewPassword(r.FormValue("password"))
	if err != nil {
		msg := fmt.Sprintf("Password must be at least %d characters.", domain.MinPasswordLen)
		web.render(w, "register", view{Title: "Register", Flash: msg, FlashKind: "err"})
		return
	}
	user, err := web.accounts.CreateUser(r.Context(), username, password)
	if err != nil {
		msg := "Could not create account."
		if errors.Is(err, domain.ErrUserExists) {
			msg = "That username is taken."
		}
		web.render(w, "register", view{Title: "Register", Flash: msg, FlashKind: "err"})
		return
	}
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
	web.render(w, "admin", view{Title: "Admin", User: user, AdminVaults: vaults})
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
