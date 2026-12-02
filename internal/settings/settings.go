// Package settings holds what people set up in the browser (language, date
// format, watched folder, who may connect, AI), stores it in the database
// and tells the rest of paperfull when it changes.
//
// Flags and environment variables still work and win: a setting given that
// way is shown as fixed in the browser. Everything else has a sensible
// default, so paperfull works before anyone has opened the setup page.
package settings

import (
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	"paperfull/internal/store"
	"paperfull/internal/system"
)

type Settings struct {
	Languages []string `json:"languages"`  // tesseract codes, e.g. ["deu", "eng"]
	DateOrder string   `json:"date_order"` // "DMY" or "MDY"
	// ConsumeDir is the watched folder; "" = off.
	ConsumeDir string `json:"consume_dir"`
	// Network: reachable from other devices (needs a password).
	Network      bool   `json:"network"`
	PasswordHash string `json:"password_hash,omitempty"`
	// SessionKey signs login cookies; a new one signs everybody out.
	SessionKey string `json:"session_key,omitempty"`
	AIURL      string `json:"ai_url"`   // "" = no AI
	AIModel    string `json:"ai_model"` // Ollama model name
	TrashDays  int    `json:"trash_days"`
	SetupDone  bool   `json:"setup_done"`
}

// Fixed tells which settings were given as flags or environment variables
// (and can't be changed in the browser): setting name -> where it was set.
type Fixed map[string]string

// Field names used in Fixed.
const (
	FieldLanguages = "languages"
	FieldDateOrder = "date_order"
	FieldConsume   = "consume_dir"
	FieldNetwork   = "network" // the listen address
	FieldPassword  = "password"
	FieldAI        = "ai"
	FieldTrash     = "trash_days"
)

// Overrides are the values given as flags or environment variables. Only
// the fields named in Fixed are used.
type Overrides struct {
	Settings
	Token string // a plain password (-token)
}

type Manager struct {
	store *store.Store
	fixed Fixed
	over  Overrides
	// OnChange runs after settings were saved, with the old and new ones.
	// An error is reported to the person who saved; the settings stay saved.
	OnChange func(old, new Settings) error

	mu  sync.RWMutex
	cur Settings
	// Bearer tokens that matched the password, so the slow password hash
	// doesn't have to run for every API request.
	okTokens map[[32]byte]bool
}

const storeKey = "settings"

// Load reads the saved settings and fills in defaults.
func Load(ctx context.Context, st *store.Store, def Settings, fixed Fixed, over Overrides) (*Manager, error) {
	m := &Manager{store: st, fixed: fixed, over: over, okTokens: map[[32]byte]bool{}}
	cur := def
	raw, ok, err := st.Setting(ctx, storeKey)
	if err != nil {
		return nil, err
	}
	if ok {
		if err := json.Unmarshal([]byte(raw), &cur); err != nil {
			return nil, fmt.Errorf("reading saved settings: %w", err)
		}
	}
	if cur.SessionKey == "" {
		cur.SessionKey = randomKey()
	}
	if !ok {
		// An archive from before the setup page existed: it's set up.
		if n, err := st.Stats(ctx); err == nil && n.Documents+n.Trash > 0 {
			cur.SetupDone = true
		}
		b, _ := json.Marshal(cur)
		if err := st.SetSetting(ctx, storeKey, string(b)); err != nil {
			return nil, err
		}
	}
	m.cur = cur
	return m, nil
}

// Defaults are the settings before anyone changed them: language and date
// format from the system's locale, scans folder in the home folder.
func Defaults(dataDir string) Settings {
	locale := ""
	for _, k := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		if v := os.Getenv(k); v != "" && v != "C" && v != "POSIX" && !strings.HasPrefix(v, "C.") {
			locale = v
			break
		}
	}
	return Settings{
		Languages:  DefaultLanguages(locale, system.InstalledLanguages()),
		DateOrder:  DateOrderFor(locale),
		ConsumeDir: DefaultConsumeDir(dataDir),
		AIModel:    "",
		TrashDays:  30,
	}
}

// DefaultLanguages picks the locale's language plus English, as far as
// they're installed.
func DefaultLanguages(locale string, installed []string) []string {
	var out []string
	for _, l := range []string{system.LanguageForISO(locale), "eng"} {
		if l != "" && slices.Contains(installed, l) && !slices.Contains(out, l) {
			out = append(out, l)
		}
	}
	if len(out) == 0 && len(installed) > 0 {
		out = append(out, installed[0])
	}
	return out
}

// DateOrderFor guesses how dates are written where locale is used:
// month first in the US and a few other places, day first nearly
// everywhere else.
func DateOrderFor(locale string) string {
	l := strings.ToLower(strings.NewReplacer("-", "_").Replace(locale))
	for _, p := range []string{"en_us", "en_ph", "en_ca", "es_us", "en_fm", "en_mh"} {
		if strings.HasPrefix(l, p) {
			return "MDY"
		}
	}
	return "DMY"
}

// DefaultConsumeDir is ~/Scans/inbox for a person, or <data>/inbox for a
// system service that has no real home folder.
func DefaultConsumeDir(dataDir string) string {
	home, err := os.UserHomeDir()
	if err == nil && home != "/" && !strings.HasPrefix(home, "/var/") && !strings.HasPrefix(home, "/srv/") {
		return filepath.Join(home, "Scans", "inbox")
	}
	abs, _ := filepath.Abs(dataDir)
	return filepath.Join(abs, "inbox")
}

// Get returns the settings in effect: saved ones, with flags and
// environment variables on top.
func (m *Manager) Get() Settings {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.effective(m.cur)
}

func (m *Manager) effective(s Settings) Settings {
	o := m.over.Settings
	if _, ok := m.fixed[FieldLanguages]; ok {
		s.Languages = o.Languages
	}
	if _, ok := m.fixed[FieldDateOrder]; ok {
		s.DateOrder = o.DateOrder
	}
	if _, ok := m.fixed[FieldConsume]; ok {
		s.ConsumeDir = o.ConsumeDir
	}
	if _, ok := m.fixed[FieldNetwork]; ok {
		s.Network = o.Network
	}
	if _, ok := m.fixed[FieldAI]; ok {
		s.AIURL, s.AIModel = o.AIURL, o.AIModel
	}
	if _, ok := m.fixed[FieldTrash]; ok {
		s.TrashDays = o.TrashDays
	}
	return s
}

// Fixed reports which settings come from flags or environment variables.
func (m *Manager) Fixed() Fixed { return m.fixed }

// Update changes settings. Fields that are fixed are left alone.
func (m *Manager) Update(ctx context.Context, change func(*Settings)) error {
	m.mu.Lock()
	old := m.effective(m.cur)
	next := m.cur
	change(&next)
	if err := validate(&next); err != nil {
		m.mu.Unlock()
		return err
	}
	if next.Network && !m.hasPassword(next) {
		m.mu.Unlock()
		return errors.New("set a password before allowing other devices to connect")
	}
	b, _ := json.Marshal(next)
	if err := m.store.SetSetting(ctx, storeKey, string(b)); err != nil {
		m.mu.Unlock()
		return err
	}
	m.cur = next
	eff := m.effective(next)
	m.mu.Unlock()
	if m.OnChange != nil {
		return m.OnChange(old, eff)
	}
	return nil
}

func validate(s *Settings) error {
	if len(s.Languages) == 0 {
		return errors.New("pick at least one language")
	}
	if s.DateOrder != "DMY" && s.DateOrder != "MDY" {
		return fmt.Errorf("date order must be DMY or MDY, not %q", s.DateOrder)
	}
	if s.TrashDays < 0 {
		return errors.New("days in the trash can't be negative")
	}
	if d := strings.TrimSpace(s.ConsumeDir); d != "" {
		if strings.HasPrefix(d, "~/") {
			if home, err := os.UserHomeDir(); err == nil {
				d = filepath.Join(home, d[2:])
			}
		}
		if !filepath.IsAbs(d) {
			return fmt.Errorf("the watched folder must be a full path, like /home/you/Scans")
		}
		if err := CheckFolder(d); err != nil {
			return err
		}
		s.ConsumeDir = filepath.Clean(d)
	} else {
		s.ConsumeDir = ""
	}
	if s.AIURL != "" && !strings.HasPrefix(s.AIURL, "http://") && !strings.HasPrefix(s.AIURL, "https://") {
		s.AIURL = "http://" + s.AIURL
	}
	s.AIURL = strings.TrimRight(s.AIURL, "/")
	if s.AIURL != "" && s.AIModel == "" {
		return errors.New("pick an AI model, or turn AI suggestions off")
	}
	return nil
}

// CheckFolder makes sure paperfull can use dir as watched folder: it is
// created if needed and must be writable (files are removed once stored).
func CheckFolder(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("can't create the folder %s: %w", dir, unwrapPath(err))
	}
	f, err := os.CreateTemp(dir, ".paperfull-check-*")
	if errors.Is(err, syscall.EROFS) {
		return fmt.Errorf("paperfull isn't allowed to use %s: the system service may only change its own folder, %s. To use another one, run `sudo systemctl edit paperfull`, add the two lines [Service] and ReadWritePaths=%s, and restart it", dir, os.Getenv("HOME"), dir)
	}
	if err != nil {
		return fmt.Errorf("paperfull can't write to %s (%v). Pick a folder it may change, or fix the permissions", dir, unwrapPath(err))
	}
	f.Close()
	os.Remove(f.Name())
	return nil
}

func unwrapPath(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

// ---- password and sessions ----

const pbkdf2Rounds = 600_000

// HashPassword makes a stored form of a password.
func HashPassword(pw string) string {
	salt := make([]byte, 16)
	rand.Read(salt)
	key, _ := pbkdf2.Key(sha256.New, pw, salt, pbkdf2Rounds, 32)
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", pbkdf2Rounds, base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key))
}

func checkHash(hash, pw string) bool {
	parts := strings.Split(hash, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return false
	}
	var rounds int
	fmt.Sscan(parts[1], &rounds)
	salt, err1 := base64.RawStdEncoding.DecodeString(parts[2])
	want, err2 := base64.RawStdEncoding.DecodeString(parts[3])
	if err1 != nil || err2 != nil || rounds < 1 {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, pw, salt, rounds, len(want))
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1
}

func (m *Manager) hasPassword(s Settings) bool {
	return m.over.Token != "" || s.PasswordHash != ""
}

// PasswordRequired reports whether signing in is needed.
func (m *Manager) PasswordRequired() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.hasPassword(m.cur)
}

// PasswordFixed reports whether the password comes from -token.
func (m *Manager) PasswordFixed() bool { return m.over.Token != "" }

// CheckPassword reports whether pw is the password.
func (m *Manager) CheckPassword(pw string) bool {
	if m.over.Token != "" {
		return subtle.ConstantTimeCompare([]byte(pw), []byte(m.over.Token)) == 1
	}
	m.mu.RLock()
	hash := m.cur.PasswordHash
	m.mu.RUnlock()
	return hash != "" && checkHash(hash, pw)
}

// CheckToken is CheckPassword for API requests: it remembers passwords
// that worked, as hashing for every request would be slow.
func (m *Manager) CheckToken(tok string) bool {
	h := sha256.Sum256([]byte(tok))
	m.mu.RLock()
	ok := m.okTokens[h]
	m.mu.RUnlock()
	if ok {
		return true
	}
	if !m.CheckPassword(tok) {
		return false
	}
	m.mu.Lock()
	m.okTokens[h] = true
	m.mu.Unlock()
	return true
}

// SetPassword changes the password ("" removes it, which also closes
// paperfull to other devices) and signs everybody out.
func (m *Manager) SetPassword(ctx context.Context, pw string) error {
	if m.over.Token != "" {
		return errors.New("the password is set with PAPERFULL_TOKEN and can only be changed there")
	}
	if pw != "" && len([]rune(pw)) < 8 {
		return errors.New("use at least 8 characters for the password")
	}
	hash := ""
	if pw != "" {
		hash = HashPassword(pw)
	}
	err := m.Update(ctx, func(s *Settings) {
		s.PasswordHash, s.SessionKey = hash, randomKey()
		if pw == "" {
			s.Network = false
		}
	})
	m.mu.Lock()
	m.okTokens = map[[32]byte]bool{}
	m.mu.Unlock()
	return err
}

// SessionValue is what the login cookie holds. It changes with the
// password, which signs everybody out.
func (m *Manager) SessionValue() string {
	if m.over.Token != "" {
		h := sha256.Sum256([]byte("paperfull-session:" + m.over.Token))
		return hex.EncodeToString(h[:])
	}
	m.mu.RLock()
	key := m.cur.SessionKey
	m.mu.RUnlock()
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte("paperfull-session"))
	return hex.EncodeToString(mac.Sum(nil))
}

func randomKey() string {
	b := make([]byte, 32)
	rand.Read(b)
	return hex.EncodeToString(b)
}
