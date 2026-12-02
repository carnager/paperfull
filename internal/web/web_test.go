package web

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"

	"paperfull/internal/classify"
	"paperfull/internal/ingest"
	"paperfull/internal/settings"
	"paperfull/internal/store"
)

func newServer(t *testing.T) (*Server, http.Handler, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cls := classify.New(st, log)
	in, err := ingest.New(ingest.Config{DataDir: filepath.Join(dir, "data"), Workers: 1}, st, cls, log)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go in.Run(ctx)
	sets, err := settings.Load(ctx, st, settings.Settings{Languages: []string{"eng"}, DateOrder: "DMY", TrashDays: 30, SetupDone: true},
		settings.Fixed{}, settings.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Store: st, Ingester: in, Cls: cls, Log: log, Settings: sets, Port: 8484}
	return s, s.Handler(), st
}

func get(t *testing.T, h http.Handler, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec.Code, rec.Body.String()
}

// Every page renders, with and without documents.
func TestPagesRender(t *testing.T) {
	s, h, st := newServer(t)
	pages := []string{"/", "/inbox", "/activity", "/organize/tags", "/organize/correspondents", "/organize/document_types",
		"/?q=tag:none+after:2024", "/?q=after:bad", "/?text=strom&f=from:x", "/login"}
	check := func() {
		for _, p := range pages {
			code, body := get(t, h, p)
			if code != 200 || strings.Contains(body, "template error") {
				t.Errorf("%s: %d %s", p, code, body[:min(len(body), 300)])
			}
		}
	}
	check()

	// Add a document through the API and check the pages again.
	f := filepath.Join(t.TempDir(), "note.txt")
	os.WriteFile(f, []byte("Stadtwerke Musterstadt\nRechnung vom 11.03.2026"), 0o644)
	task := s.Ingester.Submit(f, "note.txt", ingest.Options{}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	task, _ = s.Ingester.Wait(ctx, task.ID)
	if task.Status != ingest.StatusDone {
		t.Fatalf("adding a document: %s %s", task.Status, task.Error)
	}
	st.CreateEntity(context.Background(), store.KindTag, store.Entity{Name: "Strom", Color: "#46a758"})
	pages = append(pages, "/trash", "/documents/1", "/api/documents/1/thumb", "/api/documents", "/api/documents/1", "/?q=strom&partial=1")
	check()
	if code, _ := get(t, h, "/documents/999"); code != 404 {
		t.Errorf("missing document: %d", code)
	}
}

func TestAuth(t *testing.T) {
	s, h, _ := newServer(t)
	if err := s.Settings.SetPassword(context.Background(), "secret-pw"); err != nil {
		t.Fatal(err)
	}
	if code, _ := get(t, h, "/api/documents"); code != 401 {
		t.Errorf("API without token: %d", code)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Errorf("UI without login: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	req := httptest.NewRequest(http.MethodGet, "/api/documents", nil)
	req.Header.Set("Authorization", "Bearer secret-pw")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Errorf("API with token: %d", rec.Code)
	}
}

func TestUnlockEndpoint(t *testing.T) {
	s, h, _ := newServer(t)
	p := filepath.Join(t.TempDir(), "locked.pdf")
	if err := api.EncryptFile(context.Background(), "../../samples/Stromrechnung-2025.pdf", p, model.NewAESConfiguration("geheim", "x", 256)); err != nil {
		t.Fatal(err)
	}
	task := s.Ingester.Submit(p, "locked.pdf", ingest.Options{}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	task, _ = s.Ingester.Wait(ctx, task.ID)
	if task.Status != ingest.StatusPassword {
		t.Fatalf("status %s", task.Status)
	}
	post := func(body string) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/tasks/"+task.ID+"/unlock", strings.NewReader(body)))
		return rec.Code
	}
	if code := post(`{"password":"falsch"}`); code != http.StatusForbidden {
		t.Errorf("wrong password: %d", code)
	}
	if code, body := get(t, h, "/activity"); code != 200 || !strings.Contains(body, `data-unlock="`+task.ID+`"`) {
		t.Errorf("activity page should offer to unlock (%d)", code)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/tasks/"+task.ID, nil))
	if rec.Code != http.StatusNoContent {
		t.Errorf("discard: %d", rec.Code)
	}
	if code := post(`{"password":"geheim"}`); code != http.StatusConflict {
		t.Errorf("unlock after discard: %d", code)
	}
}

// A page on another website must not be able to change anything, e.g. by
// submitting a hidden form to http://127.0.0.1:8484/documents/1/delete.
func TestCrossSiteRequestsBlocked(t *testing.T) {
	_, h, _ := newServer(t)
	post := func(headers map[string]string) int {
		req := httptest.NewRequest(http.MethodPost, "/documents/1/delete", nil)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for name, hd := range map[string]map[string]string{
		"modern browser": {"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"},
		"older browser":  {"Origin": "https://evil.example"},
		"sibling site":   {"Sec-Fetch-Site": "same-site", "Origin": "https://evil.example.com"},
	} {
		if code := post(hd); code != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", name, code)
		}
	}
	// Our own pages and scripts (no browser headers) still work; 404
	// because there is no document 1.
	for name, hd := range map[string]map[string]string{
		"own page": {"Sec-Fetch-Site": "same-origin", "Origin": "http://example.com"},
		"script":   {},
	} {
		if code := post(hd); code == http.StatusForbidden {
			t.Errorf("%s was blocked", name)
		}
	}
}

// Without a token on localhost, a web page could still read everything via
// DNS rebinding (evil.example resolving to 127.0.0.1). Only localhost names
// are answered then.
func TestLocalOnlyHost(t *testing.T) {
	s, h, _ := newServer(t)
	s.LocalOnly.Store(true)
	code := func(host string) int {
		req := httptest.NewRequest(http.MethodGet, "/api/documents", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, host := range []string{"127.0.0.1:8484", "localhost:8484", "[::1]:8484", "paperfull.localhost"} {
		if c := code(host); c != 200 {
			t.Errorf("%s: %d", host, c)
		}
	}
	if c := code("evil.example:8484"); c != http.StatusForbidden {
		t.Errorf("rebinding host: %d, want 403", c)
	}
	s.Settings.SetPassword(context.Background(), "secret-pw") // with a password the host doesn't matter (reverse proxies)
	if c := code("docs.example.com"); c != http.StatusUnauthorized {
		t.Errorf("with token: %d, want 401", c)
	}
}

func TestUploadIsQueuedDurably(t *testing.T) {
	s, h, _ := newServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/documents?filename=brief.txt&wait=true", strings.NewReader("Stadtwerke Musterstadt\nRechnung vom 11.03.2026"))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body)
	}
	for _, d := range []string{s.Ingester.TmpDir(), s.Ingester.QueueDir()} {
		if left, _ := os.ReadDir(d); len(left) != 0 {
			t.Errorf("%s not cleaned up: %d files", d, len(left))
		}
	}
}

func TestTrashThroughTheUI(t *testing.T) {
	s, h, st := newServer(t)
	f := filepath.Join(t.TempDir(), "note.txt")
	os.WriteFile(f, []byte("Stadtwerke Musterstadt\nRechnung vom 11.03.2026"), 0o644)
	task := s.Ingester.Submit(f, "note.txt", ingest.Options{}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s.Ingester.Wait(ctx, task.ID)
	post := func(path string) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, nil))
		return rec.Code
	}
	if code := post("/documents/1/delete"); code != http.StatusSeeOther {
		t.Fatalf("delete: %d", code)
	}
	if d, _ := st.GetDocument(ctx, 1); d.Deleted == "" {
		t.Fatal("should be in the trash, not gone")
	}
	for _, p := range []string{"/trash", "/documents/1", "/api/documents/1/original"} {
		if code, body := get(t, h, p); code != 200 || strings.Contains(body, "template error") {
			t.Errorf("%s: %d", p, code)
		}
	}
	if _, body := get(t, h, "/trash"); !strings.Contains(body, "note") {
		t.Error("trash page doesn't list the document")
	}
	if _, body := get(t, h, "/"); strings.Contains(body, `href="/documents/1"`) {
		t.Error("trashed document still listed")
	}
	if code := post("/documents/1/restore"); code != http.StatusSeeOther {
		t.Fatalf("restore: %d", code)
	}
	if d, _ := st.GetDocument(ctx, 1); d.Deleted != "" {
		t.Fatal("not restored")
	}
	post("/documents/1/delete")
	if code := post("/trash/empty"); code != http.StatusSeeOther {
		t.Fatalf("empty: %d", code)
	}
	if _, err := st.GetDocument(ctx, 1); err == nil {
		t.Error("emptying the trash should delete it")
	}
}

func postForm(t *testing.T, h http.Handler, path string, form url.Values, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestFirstStartGoesToSetup(t *testing.T) {
	s, h, _ := newServer(t)
	s.Settings.Update(context.Background(), func(c *settings.Settings) { c.SetupDone = false })
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/setup" {
		t.Fatalf("first start: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	if code, body := get(t, h, "/setup"); code != 200 || !strings.Contains(body, "Welcome to paperfull") {
		t.Fatalf("setup page: %d", code)
	}
	// The API keeps working for scripts.
	if code, _ := get(t, h, "/api/stats"); code != 200 {
		t.Errorf("api during setup: %d", code)
	}

	folder := filepath.Join(t.TempDir(), "Scans", "inbox")
	rec = postForm(t, h, "/setup", url.Values{"lang": {"eng"}, "date_order": {"MDY"}, "watch": {"1"},
		"consume_dir": {folder}, "access": {"local"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("saving setup: %d %s", rec.Code, rec.Body)
	}
	got := s.Settings.Get()
	if !got.SetupDone || got.DateOrder != "MDY" || got.ConsumeDir != folder {
		t.Errorf("saved: %+v", got)
	}
	if _, err := os.Stat(folder); err != nil {
		t.Error("watched folder should be created")
	}
	if code, _ := get(t, h, "/"); code != 200 {
		t.Errorf("after setup: %d", code)
	}
}

func TestNetworkAccessNeedsPassword(t *testing.T) {
	s, h, _ := newServer(t)
	base := url.Values{"lang": {"eng"}, "date_order": {"DMY"}, "access": {"network"}}
	if rec := postForm(t, h, "/settings", base); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "password") {
		t.Errorf("network without password: %d", rec.Code)
	}
	if s.Settings.Get().Network {
		t.Fatal("must not open up without a password")
	}
	mismatch := url.Values{"lang": {"eng"}, "date_order": {"DMY"}, "access": {"network"}, "password": {"long-enough"}, "password2": {"different!"}}
	if rec := postForm(t, h, "/settings", mismatch); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("mismatch: %d", rec.Code)
	}
	ok := url.Values{"lang": {"eng"}, "date_order": {"DMY"}, "access": {"network"}, "password": {"long-enough"}, "password2": {"long-enough"}}
	rec := postForm(t, h, "/settings", ok)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("with password: %d %s", rec.Code, rec.Body)
	}
	if !s.Settings.Get().Network || !s.Settings.CheckPassword("long-enough") {
		t.Fatal("not saved")
	}
	// The person who set it stays signed in.
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == cookieName {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("no login cookie after setting the password")
	}
	req := httptest.NewRequest(http.MethodGet, "/settings", nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Errorf("signed in after setting password: %d", rec.Code)
	}
	// Others have to sign in.
	if code, _ := get(t, h, "/api/stats"); code != 401 {
		t.Errorf("without login: %d", code)
	}
}

func TestSettingsPageRenders(t *testing.T) {
	_, h, _ := newServer(t)
	code, body := get(t, h, "/settings")
	if code != 200 || strings.Contains(body, "template error") || !strings.Contains(body, "Who can open paperfull?") {
		t.Fatalf("%d %s", code, body[:min(len(body), 400)])
	}
}

func TestMergeTypes(t *testing.T) {
	_, h, st := newServer(t)
	ctx := context.Background()
	a, _ := st.CreateEntity(ctx, store.KindDocumentType, store.Entity{Name: "Rechnung", Algorithm: "auto"})
	b, _ := st.CreateEntity(ctx, store.KindDocumentType, store.Entity{Name: "Rechnungen", Algorithm: "auto"})
	c, _ := st.CreateEntity(ctx, store.KindDocumentType, store.Entity{Name: "Invoice", Algorithm: "auto"})
	st.InsertDocument(ctx, store.NewDocument{Title: "x", Created: "2024-01-01", Checksum: "x", DocumentTypeID: &b})

	if code, body := get(t, h, "/organize/document_types"); code != 200 || !strings.Contains(body, "/merge") {
		t.Fatalf("organize page should offer merging: %d", code)
	}
	rec := postForm(t, h, fmt.Sprintf("/organize/document_types/%d/merge", b), url.Values{"into": {fmt.Sprint(a)}})
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "Merged") {
		t.Fatalf("merge: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	if d, _ := st.GetDocument(ctx, 1); d.DocumentType == nil || d.DocumentType.ID != a {
		t.Errorf("document should have the merged-into type, got %+v", d.DocumentType)
	}
	// Nothing picked: an error, nothing removed.
	rec = postForm(t, h, fmt.Sprintf("/organize/document_types/%d/merge", c), url.Values{"into": {""}})
	if !strings.Contains(rec.Header().Get("Location"), "err=") {
		t.Errorf("merging without a target should say so: %s", rec.Header().Get("Location"))
	}

	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/document_types/%d/merge", c), strings.NewReader(fmt.Sprintf(`{"into": %d}`, a)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("api merge: %d %s", w.Code, w.Body)
	}
	if es, _ := st.ListEntities(ctx, store.KindDocumentType); len(es) != 1 || es[0].Name != "Rechnung" {
		t.Errorf("left: %+v", es)
	}
}
