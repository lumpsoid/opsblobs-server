// Package web serves the account UI: register, log in, and mint/revoke the
// Bearer API tokens that devices use against the sync endpoints.
package web

import (
	"embed"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/lumpsoid/obsidian-sync-server/internal/config"
	"github.com/lumpsoid/obsidian-sync-server/internal/store"
)

//go:embed templates/*.html
var templatesFS embed.FS

const sessionCookie = "vsync_session"

// Web holds the dependencies for the account UI.
type Web struct {
	Store *store.Store
	Cfg   *config.Config
	Log   *slog.Logger

	tpl map[string]*template.Template
}

// New parses the templates and returns a ready Web handler.
func New(st *store.Store, cfg *config.Config, log *slog.Logger) (*Web, error) {
	funcs := template.FuncMap{
		"fmtTime":  func(t time.Time) string { return t.Format("2006-01-02 15:04") },
		"fmtBytes": humanBytes,
	}
	pages := []string{"login", "register", "dashboard"}
	tpl := make(map[string]*template.Template, len(pages))
	for _, p := range pages {
		t, err := template.New("layout").Funcs(funcs).ParseFS(templatesFS,
			"templates/layout.html", "templates/"+p+".html")
		if err != nil {
			return nil, fmt.Errorf("parse %s template: %w", p, err)
		}
		tpl[p] = t
	}
	return &Web{Store: st, Cfg: cfg, Log: log, tpl: tpl}, nil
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
	mux.HandleFunc("POST /tokens", web.handleCreateToken)
	mux.HandleFunc("POST /tokens/delete", web.handleDeleteToken)
}

// ── View model ────────────────────────────────────────────────────────────────

type view struct {
	Title             string
	User              *store.User
	Flash             string
	FlashKind         string // "ok" | "err"
	AllowRegistration bool
	// dashboard fields
	Tokens   []store.APIToken
	Vaults   []store.VaultInfo
	NewToken string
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

func (web *Web) currentUser(r *http.Request) *store.User {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil
	}
	u, err := web.Store.UserForSession(r.Context(), c.Value)
	if err != nil {
		return nil
	}
	return u
}

func (web *Web) setSession(w http.ResponseWriter, r *http.Request, userID int64) error {
	raw, err := web.Store.CreateSession(r.Context(), userID, web.Cfg.SessionTTL)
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
		_ = web.Store.DeleteSession(r.Context(), c.Value)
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
	user, err := web.Store.Authenticate(r.Context(), r.FormValue("username"), r.FormValue("password"))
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
	user, err := web.Store.CreateUser(r.Context(), r.FormValue("username"), r.FormValue("password"))
	if err != nil {
		msg := "Could not create account."
		if err == store.ErrUserExists {
			msg = "That username is taken."
		} else {
			msg = err.Error()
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

func (web *Web) renderDashboard(w http.ResponseWriter, r *http.Request, user *store.User, newToken string) {
	tokens, err := web.Store.ListAPITokens(r.Context(), user.ID)
	if err != nil && web.Log != nil {
		web.Log.Error("list tokens", "err", err)
	}
	vaults, err := web.Store.ListVaults(r.Context(), user.ID)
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
	plaintext, err := web.Store.CreateAPIToken(r.Context(), user.ID, r.FormValue("name"))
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
		_ = web.Store.DeleteAPIToken(r.Context(), user.ID, id)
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
