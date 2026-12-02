package web

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"paperfull/internal/llm"
	"paperfull/internal/ocr"
	"paperfull/internal/settings"
	"paperfull/internal/system"
)

// Problem is something wrong with the installation, shown on every page.
type Problem struct {
	Text    string
	Command string // what to run to fix it, if known
	Serious bool   // documents can't be added at all
}

// checkCache keeps the installation checks for a little while: they run
// programs, and every page shows them.
type checkCache struct {
	mu    sync.Mutex
	at    time.Time
	langs []string
	osd   bool
	tools []string // missing required programs
	lo    bool     // LibreOffice installed
}

func (s *Server) installed(fresh bool) (langs []string, osd bool, missing []string, lo bool) {
	c := &s.checks
	c.mu.Lock()
	defer c.mu.Unlock()
	if fresh || time.Since(c.at) > 30*time.Second {
		c.langs, c.osd = system.InstalledLanguages(), system.HasOSD()
		c.tools = nil
		for _, t := range ocr.Required {
			if _, err := exec.LookPath(t); err != nil {
				c.tools = append(c.tools, t)
			}
		}
		c.lo = ocr.FindLibreOffice() != ""
		c.at = time.Now()
	}
	return c.langs, c.osd, c.tools, c.lo
}

// problems lists what keeps paperfull from working fully.
func (s *Server) problems() []Problem {
	if s.Checks != nil {
		return s.Checks()
	}
	langs, _, missing, _ := s.installed(false)
	distro := system.Distro()
	var out []Problem
	if slices.Contains(missing, "tesseract") {
		out = append(out, Problem{Text: "Text recognition (tesseract) isn't installed, so documents can't be added.",
			Command: system.Install(distro, "tesseract"), Serious: true})
	}
	for _, t := range missing {
		if t != "tesseract" {
			out = append(out, Problem{Text: "The PDF tools (poppler) aren't installed, so documents can't be added.",
				Command: system.Install(distro, "poppler"), Serious: true})
			break
		}
	}
	if langs != nil {
		for _, l := range s.Settings.Get().Languages {
			if !slices.Contains(langs, l) {
				out = append(out, Problem{Text: fmt.Sprintf("%s isn't installed for text recognition, so it is skipped.", system.LanguageName(l)),
					Command: system.Install(distro, "lang:"+l)})
			}
		}
	}
	return out
}

// ---- setup and settings pages ----

type langOption struct {
	Code, Name string
	Checked    bool
}

type tool struct {
	Name, Why, Command string
	OK                 bool
}

type aiState struct {
	URL       string      `json:"url"`
	Reachable bool        `json:"reachable"`
	Error     string      `json:"error,omitempty"`
	Models    []llm.Model `json:"models"`
	Suggested string      `json:"suggested"`
	Download  bool        `json:"download"` // the suggested model isn't installed yet
	GPU       float64     `json:"gpu_gb"`
	Install   string      `json:"install,omitempty"` // command to install Ollama
}

type settingsPage struct {
	Base
	Setup     bool // first start
	Err, Msg  string
	S         settings.Settings
	Fixed     settings.Fixed
	Langs     []langOption
	LangHint  *Problem // the browser's language isn't installed
	Tools     []tool
	Addresses []string
	Remote    bool // the page is open on another device
	HasPW     bool
	PWFixed   bool
	AIOn      bool
	AI        aiState
	Pull      pullStatus
	Port      int
}

func defaultAIURL() string {
	if h := os.Getenv("OLLAMA_HOST"); h != "" {
		if !strings.Contains(h, "://") {
			h = "http://" + h
		}
		return strings.TrimRight(h, "/")
	}
	return "http://127.0.0.1:11434"
}

// checkAI looks for Ollama at url and suggests a model.
func (s *Server) checkAI(ctx context.Context, u string) aiState {
	st := aiState{URL: u, Models: []llm.Model{}}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	models, err := llm.Models(ctx, u)
	if err != nil {
		st.Error = err.Error()
		st.Install = system.Install(system.Distro(), "ollama")
		return st
	}
	st.Reachable, st.Models = true, models
	if pu, err := url.Parse(u); err == nil && localHost(pu.Host) {
		st.GPU = system.GPUMemoryGB() // only meaningful when Ollama runs here
	}
	st.Suggested, st.Download = llm.SuggestModel(models, st.GPU)
	return st
}

func (s *Server) settingsData(r *http.Request, setup bool, cur settings.Settings) settingsPage {
	ctx := r.Context()
	title, active := "Settings", "settings"
	if setup {
		title, active = "Welcome", "setup"
	}
	d := settingsPage{Base: s.base(ctx, title, active), Setup: setup, S: cur, Fixed: s.Settings.Fixed(),
		HasPW: s.Settings.PasswordRequired(), PWFixed: s.Settings.PasswordFixed(), Pull: s.pull.status(), Port: s.Port}
	d.Base.Problems = nil // the page explains them itself
	d.Remote = !localHost(r.Host) && !isLoopbackAddr(r.RemoteAddr)

	langs, osd, missing, lo := s.installed(true)
	for _, code := range langs {
		d.Langs = append(d.Langs, langOption{Code: code, Name: system.LanguageName(code), Checked: slices.Contains(cur.Languages, code)})
	}
	slices.SortFunc(d.Langs, func(a, b langOption) int { return strings.Compare(a.Name, b.Name) })
	distro := system.Distro()
	// The browser's own language, if tesseract doesn't have it.
	for _, tag := range strings.Split(r.Header.Get("Accept-Language"), ",") {
		code := system.LanguageForISO(strings.TrimSpace(strings.Split(tag, ";")[0]))
		if code != "" && langs != nil && !slices.Contains(langs, code) {
			d.LangHint = &Problem{Text: system.LanguageName(code) + " isn't installed yet.", Command: system.Install(distro, "lang:"+code)}
		}
		break
	}

	d.Tools = []tool{
		{Name: "Text recognition (tesseract)", Why: "reads scans and photos", OK: !slices.Contains(missing, "tesseract"), Command: system.Install(distro, "tesseract")},
		{Name: "PDF tools (poppler)", Why: "reads PDFs", OK: !slices.ContainsFunc(missing, func(t string) bool { return t != "tesseract" }), Command: system.Install(distro, "poppler")},
		{Name: "Page orientation (tesseract osd)", Why: "turns sideways scans upright", OK: osd || langs == nil, Command: system.Install(distro, "osd")},
		{Name: "LibreOffice (optional)", Why: "exact previews of Word, Excel and PowerPoint files", OK: lo, Command: system.Install(distro, "libreoffice")},
	}
	for _, ip := range system.Addresses() {
		d.Addresses = append(d.Addresses, fmt.Sprintf("http://%s:%d", ip, s.Port))
	}
	if host, err := os.Hostname(); err == nil && host != "" {
		d.Addresses = append(d.Addresses, fmt.Sprintf("http://%s:%d", host, s.Port))
	}

	aiURL := cur.AIURL
	if aiURL == "" {
		aiURL = defaultAIURL()
	}
	d.AI = s.checkAI(ctx, aiURL)
	d.AIOn = cur.AIURL != ""
	if setup && !d.AIOn && d.AI.Reachable && !d.AI.Download {
		d.AIOn = true // found Ollama with a good model: use it
	}
	if d.S.AIModel == "" {
		d.S.AIModel = d.AI.Suggested
	}
	return d
}

func isLoopbackAddr(addr string) bool {
	host, _, _ := net.SplitHostPort(addr)
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *Server) uiSetup(w http.ResponseWriter, r *http.Request) {
	if s.Settings.Get().SetupDone {
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
		return
	}
	cur := s.Settings.Get()
	// Guess from the browser, which knows the person better than the server.
	if tag := strings.Split(r.Header.Get("Accept-Language"), ",")[0]; tag != "" {
		langs, _, _, _ := s.installed(false)
		if code := system.LanguageForISO(tag); code != "" && slices.Contains(langs, code) && !slices.Contains(cur.Languages, code) {
			cur.Languages = append([]string{code}, cur.Languages...)
		}
		if _, fixed := s.Settings.Fixed()[settings.FieldDateOrder]; !fixed {
			cur.DateOrder = settings.DateOrderFor(strings.TrimSpace(strings.Split(tag, ";")[0]))
		}
	}
	s.render(w, "settings", s.settingsData(r, true, cur))
}

func (s *Server) uiSettings(w http.ResponseWriter, r *http.Request) {
	d := s.settingsData(r, false, s.Settings.Get())
	d.Msg, d.Err = r.URL.Query().Get("msg"), r.URL.Query().Get("err")
	s.render(w, "settings", d)
}

// uiSaveSettings handles both the setup screen and the settings page.
func (s *Server) uiSaveSettings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := r.ParseForm(); err != nil {
		s.uiError(w, r, err)
		return
	}
	setup := r.URL.Path == "/setup"
	f := r.Form
	next := s.Settings.Get()
	next.Languages = f["lang"]
	next.DateOrder = f.Get("date_order")
	next.ConsumeDir = strings.TrimSpace(f.Get("consume_dir"))
	if f.Get("watch") == "" {
		next.ConsumeDir = ""
	}
	next.Network = f.Get("access") == "network"
	if f.Get("ai") != "" {
		next.AIURL, next.AIModel = strings.TrimSpace(f.Get("ai_url")), f.Get("ai_model")
	} else {
		next.AIURL = ""
	}
	if v := f.Get("trash_days"); v != "" {
		next.TrashDays, _ = strconv.Atoi(v)
	}
	// Fixed settings aren't in the form (disabled fields aren't sent).
	cur, fixed := s.Settings.Get(), s.Settings.Fixed()
	if _, ok := fixed[settings.FieldLanguages]; ok {
		next.Languages = cur.Languages
	}
	if _, ok := fixed[settings.FieldDateOrder]; ok {
		next.DateOrder = cur.DateOrder
	}
	if _, ok := fixed[settings.FieldConsume]; ok {
		next.ConsumeDir = cur.ConsumeDir
	}
	if _, ok := fixed[settings.FieldNetwork]; ok {
		next.Network = cur.Network
	}
	if _, ok := fixed[settings.FieldAI]; ok {
		next.AIURL, next.AIModel = cur.AIURL, cur.AIModel
	}
	if _, ok := fixed[settings.FieldTrash]; ok {
		next.TrashDays = cur.TrashDays
	}
	if len(next.Languages) == 0 {
		if langs, _, _, _ := s.installed(false); langs == nil {
			next.Languages = cur.Languages // tesseract missing: nothing to pick from yet
		}
	}

	fail := func(err error) {
		d := s.settingsData(r, setup, next)
		d.Err = err.Error()
		w.WriteHeader(http.StatusUnprocessableEntity)
		s.render(w, "settings", d)
	}
	pw, pw2 := f.Get("password"), f.Get("password2")
	switch {
	case pw != "" && pw != pw2:
		fail(errors.New("the two passwords don't match"))
		return
	case next.Network && pw == "" && !s.Settings.PasswordRequired():
		fail(errors.New("choose a password, so only you can open paperfull from other devices"))
		return
	}
	newPW := false
	if pw != "" {
		if err := s.Settings.SetPassword(ctx, pw); err != nil {
			fail(err)
			return
		}
		newPW = true
	} else if f.Get("remove_password") != "" && !next.Network {
		if err := s.Settings.SetPassword(ctx, ""); err != nil {
			fail(err)
			return
		}
	}
	err := s.Settings.Update(ctx, func(c *settings.Settings) {
		c.Languages, c.DateOrder, c.ConsumeDir, c.Network = next.Languages, next.DateOrder, next.ConsumeDir, next.Network
		c.AIURL, c.AIModel, c.TrashDays = next.AIURL, next.AIModel, next.TrashDays
		c.SetupDone = true
	})
	if newPW {
		s.signIn(w, r) // a new password signs everyone out, but not the person who set it
	}
	if err != nil {
		fail(err)
		return
	}
	if next.AIURL != "" {
		s.ensureModel(next.AIURL, next.AIModel)
	}
	s.touched()
	if setup {
		redirectMsg(w, r, "/", "All set. Add your first documents.")
		return
	}
	redirectMsg(w, r, "/settings", "Saved")
}

// ---- AI ----

func (s *Server) apiCheckAI(w http.ResponseWriter, r *http.Request) {
	u := strings.TrimSpace(r.URL.Query().Get("url"))
	if u == "" {
		u = defaultAIURL()
	}
	if !strings.Contains(u, "://") {
		u = "http://" + u
	}
	writeJSON(w, http.StatusOK, s.checkAI(r.Context(), strings.TrimRight(u, "/")))
}

func (s *Server) apiPullStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.pull.status())
}

// pullStatus is the state of a model download.
type pullStatus struct {
	Model   string  `json:"model,omitempty"`
	Running bool    `json:"running"`
	Text    string  `json:"text,omitempty"`
	Percent float64 `json:"percent"`
	Error   string  `json:"error,omitempty"`
	Done    bool    `json:"done"`
}

type puller struct {
	mu sync.Mutex
	st pullStatus
}

func (p *puller) status() pullStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.st
}

// ensureModel downloads the model in the background if Ollama doesn't have
// it yet. Until it's there, documents are added without AI suggestions.
func (s *Server) ensureModel(u, model string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	models, err := llm.Models(ctx, u)
	cancel()
	if err != nil || slices.ContainsFunc(models, func(m llm.Model) bool { return m.Name == model }) {
		return
	}
	s.pull.mu.Lock()
	if s.pull.st.Running {
		s.pull.mu.Unlock()
		return
	}
	s.pull.st = pullStatus{Model: model, Running: true, Text: "Starting download"}
	s.pull.mu.Unlock()
	go func() {
		s.Log.Info("downloading AI model", "model", model)
		err := llm.Pull(context.Background(), u, model, func(status string, done, total int64) {
			s.pull.mu.Lock()
			s.pull.st.Text = status
			if total > 0 {
				s.pull.st.Percent = float64(done) / float64(total) * 100
			}
			s.pull.mu.Unlock()
		})
		s.pull.mu.Lock()
		s.pull.st.Running, s.pull.st.Done = false, err == nil
		if err != nil {
			s.pull.st.Error = err.Error()
			s.Log.Error("downloading AI model", "model", model, "err", err)
		} else {
			s.pull.st.Percent, s.pull.st.Text = 100, "Ready"
			s.Log.Info("AI model ready", "model", model)
		}
		s.pull.mu.Unlock()
	}()
}
