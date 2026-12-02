// Package web serves the JSON API and the HTML interface.
package web

import (
	"crypto/subtle"
	"embed"
	"html/template"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"paperfull/internal/classify"
	"paperfull/internal/ingest"
	"paperfull/internal/settings"
	"paperfull/internal/store"
)

//go:embed assets
var assets embed.FS

type Server struct {
	Store    *store.Store
	Ingester *ingest.Ingester
	Cls      *classify.Classifier
	// Settings holds the password, watched folder and everything else that
	// is set up in the browser.
	Settings *settings.Manager
	Log      *slog.Logger
	// LocalOnly is set while listening on a loopback address only. Without
	// a password, requests must then also name this machine as their host,
	// which stops web pages from reaching paperfull through DNS rebinding.
	LocalOnly atomic.Bool
	// Port is the port paperfull listens on, for showing addresses.
	Port int
	// Checks, if set, reports problems with the installation (missing
	// programs or languages), shown on every page.
	Checks func() []Problem

	tmpl   *template.Template
	events hub
	checks checkCache
	pull   puller
}

const cookieName = "paperfull_session"

func (s *Server) Handler() http.Handler {
	s.tmpl = template.Must(template.New("").Funcs(funcs).ParseFS(assets, "assets/*.html"))
	mux := http.NewServeMux()
	if s.Ingester != nil {
		s.Ingester.OnTask = s.taskEvent
	}
	mux.HandleFunc("GET /api/events", s.apiEvents)

	// JSON API
	mux.HandleFunc("GET /api/documents", s.apiSearch)
	mux.HandleFunc("POST /api/documents", s.apiUpload)
	mux.HandleFunc("POST /api/documents/bulk", s.apiBulk)
	mux.HandleFunc("GET /api/documents/{id}", s.apiGetDocument)
	mux.HandleFunc("PATCH /api/documents/{id}", s.apiPatchDocument)
	mux.HandleFunc("DELETE /api/documents/{id}", s.apiDeleteDocument)
	mux.HandleFunc("GET /api/documents/{id}/original", s.serveFile(false, true))
	mux.HandleFunc("GET /api/documents/{id}/archive", s.serveFile(true, true))
	mux.HandleFunc("GET /api/documents/{id}/preview", s.serveFile(true, false))
	mux.HandleFunc("GET /api/documents/{id}/thumb", s.serveThumb)
	mux.HandleFunc("GET /api/documents/{id}/suggestions", s.apiSuggestions)
	mux.HandleFunc("POST /api/documents/{id}/reprocess", s.apiReprocess)
	mux.HandleFunc("POST /api/documents/{id}/restore", s.apiRestoreDocument)
	mux.HandleFunc("POST /api/trash/empty", s.apiEmptyTrash)
	mux.HandleFunc("POST /api/documents/{id}/ai", s.apiAISuggest)
	mux.HandleFunc("GET /api/tasks", s.apiTasks)
	mux.HandleFunc("GET /api/tasks/{id}", s.apiTask)
	mux.HandleFunc("POST /api/tasks/{id}/unlock", s.apiUnlock)
	mux.HandleFunc("DELETE /api/tasks/{id}", s.apiDiscardTask)
	mux.HandleFunc("GET /api/stats", s.apiStats)
	mux.HandleFunc("POST /api/retrain", s.apiRetrain)
	mux.HandleFunc("GET /api/{kind}", s.apiListEntities)
	mux.HandleFunc("POST /api/{kind}", s.apiCreateEntity)
	mux.HandleFunc("GET /api/{kind}/{id}", s.apiGetEntity)
	mux.HandleFunc("PATCH /api/{kind}/{id}", s.apiUpdateEntity)
	mux.HandleFunc("DELETE /api/{kind}/{id}", s.apiDeleteEntity)
	mux.HandleFunc("POST /api/{kind}/{id}/merge", s.apiMergeEntity)

	// HTML interface
	mux.HandleFunc("GET /{$}", s.uiList)
	mux.HandleFunc("GET /inbox", s.uiInbox)
	mux.HandleFunc("POST /bulk", s.uiBulk)
	mux.HandleFunc("GET /documents/{id}", s.uiDocument)
	mux.HandleFunc("GET /documents/{id}/view", s.uiOfficeView)
	mux.HandleFunc("POST /documents/{id}", s.uiSaveDocument)
	mux.HandleFunc("POST /documents/{id}/delete", s.uiDeleteDocument)
	mux.HandleFunc("POST /documents/{id}/reprocess", s.uiReprocess)
	mux.HandleFunc("POST /documents/{id}/restore", s.uiRestoreDocument)
	mux.HandleFunc("POST /documents/{id}/delete-forever", s.uiDeleteForever)
	mux.HandleFunc("GET /trash", s.uiTrash)
	mux.HandleFunc("POST /trash/empty", s.uiEmptyTrash)
	mux.HandleFunc("GET /organize/{kind}", s.uiOrganize)
	mux.HandleFunc("POST /organize/{kind}", s.uiCreateEntity)
	mux.HandleFunc("POST /organize/{kind}/{id}", s.uiUpdateEntity)
	mux.HandleFunc("POST /organize/{kind}/{id}/delete", s.uiDeleteEntity)
	mux.HandleFunc("POST /organize/{kind}/{id}/merge", s.uiMergeEntity)
	mux.HandleFunc("GET /activity", s.uiActivity)
	mux.HandleFunc("GET /setup", s.uiSetup)
	mux.HandleFunc("POST /setup", s.uiSaveSettings)
	mux.HandleFunc("GET /settings", s.uiSettings)
	mux.HandleFunc("POST /settings", s.uiSaveSettings)
	mux.HandleFunc("GET /api/setup/ai", s.apiCheckAI)
	mux.HandleFunc("GET /api/setup/ai/pull", s.apiPullStatus)
	mux.HandleFunc("GET /login", s.uiLogin)
	mux.HandleFunc("POST /login", s.uiLoginPost)
	mux.HandleFunc("POST /logout", s.uiLogout)
	static, _ := fs.Sub(assets, "assets")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))

	// Forms and fetches from other websites must not change anything here.
	// The browser says where a request comes from (Sec-Fetch-Site, Origin);
	// scripts using the API send neither and are not affected.
	cop := http.NewCrossOriginProtection()
	cop.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.Log.Warn("blocked a request from another website", "method", r.Method, "path", r.URL.Path, "origin", r.Header.Get("Origin"))
		http.Error(w, "Requests from other websites are not allowed.", http.StatusForbidden)
	}))
	return s.logRequests(s.checkHost(cop.Handler(s.auth(mux))))
}

func (s *Server) checkHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.LocalOnly.Load() && !s.Settings.PasswordRequired() && !localHost(r.Host) {
			http.Error(w, "paperfull only answers to localhost here. To reach it from other devices, allow that in Settings (it asks for a password).", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func localHost(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = hostport
	}
	host = strings.Trim(host, "[]")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *Server) authorized(r *http.Request) bool {
	if !s.Settings.PasswordRequired() {
		return true
	}
	if h := r.Header.Get("Authorization"); h != "" {
		for _, p := range []string{"Bearer ", "Token "} {
			if strings.HasPrefix(h, p) {
				return s.Settings.CheckToken(strings.TrimPrefix(h, p))
			}
		}
	}
	if c, err := r.Cookie(cookieName); err == nil {
		return subtle.ConstantTimeCompare([]byte(c.Value), []byte(s.Settings.SessionValue())) == 1
	}
	return false
}

// signIn gives the browser a login cookie.
func (s *Server) signIn(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: s.Settings.SessionValue(), Path: "/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, MaxAge: 90 * 24 * 3600, Secure: r.TLS != nil,
	})
}

func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == "/login" || strings.HasPrefix(p, "/static/") || s.authorized(r) {
			// Before the first setup, pages lead to the setup screen.
			if r.Method == http.MethodGet && !s.Settings.Get().SetupDone && !strings.HasPrefix(p, "/api/") &&
				!strings.HasPrefix(p, "/static/") && p != "/setup" && p != "/login" {
				http.Redirect(w, r, "/setup", http.StatusSeeOther)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(p, "/api/") {
			writeError(w, http.StatusUnauthorized, "missing or wrong token (send 'Authorization: Bearer <token>')")
			return
		}
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

// Unwrap lets http.ResponseController reach Flush (needed for live events).
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: 200}
		next.ServeHTTP(sw, r)
		if strings.HasPrefix(r.URL.Path, "/static/") || strings.HasSuffix(r.URL.Path, "/thumb") {
			return
		}
		s.Log.Debug("http", "method", r.Method, "path", r.URL.Path, "status", sw.status, "took", time.Since(start).Round(time.Millisecond))
	})
}
