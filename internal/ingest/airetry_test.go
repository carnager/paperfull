package ingest

import (
	"context"
	"testing"
	"time"

	"paperfull/internal/store"
)

func TestAIRetryLater(t *testing.T) {
	e := newEnv(t, aiAnswers{"Hausrat": {Sender: "Sicherheit Plus Versicherung AG", Type: "Beitragsanpassung", Title: "Beitragsanpassung Hausrat", Date: "2026-10-15"}})
	e.aiDown.Store(true)

	plain := e.add("scan_0001.txt", insurance)
	if !plain.AIPending || plain.SuggestedSender != "" || plain.Title == "Beitragsanpassung Hausrat" {
		t.Fatalf("AI down: should be stored with guesses and marked, got pending=%v sender=%q title=%q", plain.AIPending, plain.SuggestedSender, plain.Title)
	}
	edited := e.add("scan_0002.txt", insurance+" Zweitschrift")
	mine := "My own title"
	if err := e.st.UpdateDocuments(e.ctx, []int64{edited.ID}, store.DocUpdate{Title: &mine}); err != nil {
		t.Fatal(err)
	}
	reviewed := e.add("scan_0003.txt", insurance+" Kopie")
	e.review(reviewed, "Someone", "Something")

	// Still down: nothing changes, the marks stay.
	if n := e.in.RetryAI(e.ctx); n != 0 {
		t.Fatalf("AI still down: %d done", n)
	}

	e.aiDown.Store(false)
	e.in.RetryAI(e.ctx)

	d, _ := e.st.GetDocument(e.ctx, plain.ID)
	if d.AIPending || d.SuggestedSender != "Sicherheit Plus Versicherung AG" || d.SuggestedType != "Beitragsanpassung" ||
		d.Title != "Beitragsanpassung Hausrat" || d.Created != "2026-10-15" {
		t.Errorf("late answer not applied: %+v", d)
	}
	d, _ = e.st.GetDocument(e.ctx, edited.ID)
	if d.Title != mine || d.AIPending {
		t.Errorf("a title the user typed must stay: got %q (pending %v)", d.Title, d.AIPending)
	}
	if d.SuggestedSender == "" {
		t.Errorf("untouched sender should still be filled in")
	}
	d, _ = e.st.GetDocument(e.ctx, reviewed.ID)
	if d.AIPending || name(d.Correspondent) != "Someone" || d.Title == "Beitragsanpassung Hausrat" {
		t.Errorf("reviewed document must be left alone: %+v", d)
	}
	// The files were renamed to the new title.
	if d, _ = e.st.GetDocument(e.ctx, plain.ID); d.Path == plain.Path {
		t.Errorf("files should follow the new title, still %s", d.Path)
	}
}

func TestAIRetryWaitsForImport(t *testing.T) {
	e := newEnv(t, aiAnswers{})
	e.in.mu.Lock()
	e.in.tasks["x"] = &Task{ID: "x", Status: StatusProcessing}
	e.in.mu.Unlock()
	if !e.in.busy() {
		t.Fatal("a running task should count as busy")
	}
}

func TestAIGateUrgentFirst(t *testing.T) {
	var g aiGate
	ctx := context.Background()
	g.acquire(ctx, false)

	order := make(chan string, 3)
	wait := func(name string, urgent bool) {
		go func() {
			g.acquire(ctx, urgent)
			order <- name
			g.release()
		}()
		time.Sleep(20 * time.Millisecond) // queue them in this order
	}
	wait("import", false)
	// One that gives up must not block the others.
	cctx, cancel := context.WithCancel(ctx)
	go g.acquire(cctx, true)
	time.Sleep(20 * time.Millisecond)
	cancel()
	time.Sleep(20 * time.Millisecond)
	wait("click", true)

	g.release()
	if a, b := <-order, <-order; a != "click" || b != "import" {
		t.Errorf("got %s then %s, want the click first", a, b)
	}
	// Free again.
	done := make(chan struct{})
	go func() { g.acquire(ctx, false); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("gate stuck")
	}
}

func TestFileNameTitlesGetAITitle(t *testing.T) {
	e := newEnv(t, aiAnswers{"Hausrat": {Title: "Beitragsanpassung Hausrat"}})
	// The once-per-archive pass on start has run (on an empty archive).
	for deadline := time.Now().Add(5 * time.Second); ; {
		if _, done, _ := e.st.Setting(e.ctx, fileTitlesFixed); done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pass on start didn't run")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// As older versions stored them: titled after the file.
	add := func(file, title string) int64 {
		id, err := e.st.InsertDocument(e.ctx, store.NewDocument{Title: title, Content: insurance, Created: "2026-10-15",
			Checksum: file, OriginalName: file, Inbox: true})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	byFile := add("2021-06-01-E79221E3X114452_01212024.pdf", "2021-06-01-E79221E3X114452 01212024")
	own := add("x.pdf", "Typed by me")

	e.in.markFileTitlesNow(e.ctx)
	e.in.RetryAI(e.ctx)
	if d, _ := e.st.GetDocument(e.ctx, byFile); d.Title != "Beitragsanpassung Hausrat" {
		t.Errorf("file-name title should be replaced, got %q", d.Title)
	}
	if d, _ := e.st.GetDocument(e.ctx, own); d.Title != "Typed by me" || d.AIPending {
		t.Errorf("own title must stay, got %q", d.Title)
	}
	// Only once.
	e.st.UpdateDocuments(e.ctx, []int64{byFile}, store.DocUpdate{Title: ptr("2021-06-01-E79221E3X114452 01212024")})
	e.in.markFileTitles(e.ctx)
	if d, _ := e.st.GetDocument(e.ctx, byFile); d.AIPending {
		t.Error("should run only once")
	}
}

func ptr[T any](v T) *T { return &v }
