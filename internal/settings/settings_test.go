package settings

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"paperfull/internal/store"
)

func open(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestDefaultsFromLocale(t *testing.T) {
	installed := []string{"deu", "eng", "fra"}
	for locale, want := range map[string][]string{
		"de_DE.UTF-8": {"deu", "eng"},
		"en_US.UTF-8": {"eng"},
		"fr_CH":       {"fra", "eng"},
		"ja_JP.UTF-8": {"eng"}, // not installed: English only
		"":            {"eng"},
	} {
		if got := DefaultLanguages(locale, installed); !slices.Equal(got, want) {
			t.Errorf("%q: %v, want %v", locale, got, want)
		}
	}
	if got := DefaultLanguages("de_DE", []string{"fra"}); !slices.Equal(got, []string{"fra"}) {
		t.Errorf("only French installed: %v", got)
	}
	for locale, want := range map[string]string{"en_US.UTF-8": "MDY", "en-US": "MDY", "en_GB": "DMY", "de_DE": "DMY", "": "DMY"} {
		if got := DateOrderFor(locale); got != want {
			t.Errorf("%q: %s, want %s", locale, got, want)
		}
	}
}

func TestSavedAndFixed(t *testing.T) {
	ctx := context.Background()
	st := open(t)
	def := Settings{Languages: []string{"eng"}, DateOrder: "DMY", TrashDays: 30}
	m, err := Load(ctx, st, def, Fixed{FieldTrash: "PAPERFULL_TRASH_DAYS"}, Overrides{Settings: Settings{TrashDays: 7}})
	if err != nil {
		t.Fatal(err)
	}
	if m.Get().SetupDone {
		t.Error("a new archive needs setting up")
	}
	err = m.Update(ctx, func(s *Settings) { s.DateOrder, s.TrashDays, s.SetupDone = "MDY", 99, true })
	if err != nil {
		t.Fatal(err)
	}
	if g := m.Get(); g.DateOrder != "MDY" || g.TrashDays != 7 {
		t.Errorf("got %+v: environment should win over saved", g)
	}
	// Saved across restarts.
	m2, _ := Load(ctx, st, def, Fixed{}, Overrides{})
	if g := m2.Get(); g.DateOrder != "MDY" || !g.SetupDone {
		t.Errorf("after restart: %+v", g)
	}
	if err := m2.Update(ctx, func(s *Settings) { s.Languages = nil }); err == nil {
		t.Error("no language should be refused")
	}
	if err := m2.Update(ctx, func(s *Settings) { s.ConsumeDir = "relative/dir" }); err == nil {
		t.Error("relative watched folder should be refused")
	}
}

func TestPassword(t *testing.T) {
	ctx := context.Background()
	m, _ := Load(ctx, open(t), Settings{Languages: []string{"eng"}, DateOrder: "DMY"}, Fixed{}, Overrides{})
	if m.PasswordRequired() {
		t.Fatal("no password at first")
	}
	if err := m.Update(ctx, func(s *Settings) { s.Network = true }); err == nil {
		t.Fatal("network without password must be refused")
	}
	if err := m.SetPassword(ctx, "short"); err == nil {
		t.Error("short password accepted")
	}
	before := m.SessionValue()
	if err := m.SetPassword(ctx, "correct horse"); err != nil {
		t.Fatal(err)
	}
	if !m.CheckPassword("correct horse") || m.CheckPassword("wrong horse") || !m.CheckToken("correct horse") || m.CheckToken("nope") {
		t.Error("password check wrong")
	}
	if m.SessionValue() == before {
		t.Error("a new password must sign everybody out")
	}
	m.Update(ctx, func(s *Settings) { s.Network = true })
	m.SetPassword(ctx, "")
	if m.PasswordRequired() || m.Get().Network {
		t.Error("removing the password must also close paperfull to the network")
	}
}

func TestExistingArchiveCountsAsSetUp(t *testing.T) {
	ctx := context.Background()
	st := open(t)
	if _, err := st.InsertDocument(ctx, store.NewDocument{Title: "x", Created: "2026-01-01", Checksum: "abc"}); err != nil {
		t.Fatal(err)
	}
	m, _ := Load(ctx, st, Settings{Languages: []string{"eng"}, DateOrder: "DMY"}, Fixed{}, Overrides{})
	if !m.Get().SetupDone {
		t.Error("people upgrading shouldn't be sent through setup")
	}
}
