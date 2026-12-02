package ingest

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"paperfull/internal/llm"
	"paperfull/internal/ocr"
	"paperfull/internal/store"
)

// These tests are about not losing documents when things go wrong halfway:
// restarts, failures after unlocking, crashes between database and files.

func (e *env) wait(id string) Task {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(e.ctx, 30*time.Second)
	defer cancel()
	task, _ := e.in.Wait(ctx, id)
	return task
}

// restart is a new Ingester on the same data folder, like after a reboot.
func (e *env) restart() {
	e.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	e.t.Cleanup(cancel)
	in, err := New(e.in.cfg, e.st, e.cls, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		e.t.Fatal(err)
	}
	in.ClearTmp()
	e.in, e.ctx = in, ctx
	go in.Run(ctx)
}

func dirFiles(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(dir, p)
			out = append(out, rel)
		}
		return nil
	})
	return out
}

func TestUploadSurvivesRestart(t *testing.T) {
	e := newEnv(t, nil)
	// Stop the workers, so the upload is still waiting when we "restart".
	stopped, stop := context.WithCancel(context.Background())
	stop()
	e.in, _ = New(e.in.cfg, e.st, e.cls, slog.New(slog.NewTextHandler(io.Discard, nil)))
	go e.in.Run(stopped)

	src := filepath.Join(e.dir, "upload-123")
	os.WriteFile(src, []byte(insurance), 0o644)
	task, err := e.in.SubmitFile(src, "Brief.txt", Options{Source: "upload", Title: "Hausrat"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Error("the upload should have been moved into the data folder")
	}

	e.restart()
	got := e.wait(task.ID)
	if got.Status != StatusDone {
		t.Fatalf("after restart: %s %s", got.Status, got.Error)
	}
	d, _ := e.st.GetDocument(e.ctx, got.DocumentID)
	if d.Title != "Hausrat" || d.OriginalName != "Brief.txt" {
		t.Errorf("options lost: %q %q", d.Title, d.OriginalName)
	}
	if left := dirFiles(t, e.in.QueueDir()); len(left) != 0 {
		t.Errorf("queue not cleaned up: %v", left)
	}
}

func TestShutdownMidwayKeepsUpload(t *testing.T) {
	e := newEnv(t, nil)
	// A model that answers only when the request is given up on, so the
	// document is mid-way when paperfull stops.
	asked := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) // else the server doesn't notice the client leaving
		asked <- struct{}{}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	cfg := e.in.cfg
	cfg.LLM = llm.New(srv.URL, "slow")
	ctx, stop := context.WithCancel(context.Background())
	e.in, _ = New(cfg, e.st, e.cls, slog.New(slog.NewTextHandler(io.Discard, nil)))
	go e.in.Run(ctx)

	src := filepath.Join(e.dir, "upload-1")
	os.WriteFile(src, []byte(insurance), 0o644)
	task, err := e.in.SubmitFile(src, "Brief.txt", Options{Source: "upload"})
	if err != nil {
		t.Fatal(err)
	}
	<-asked
	stop()
	if got := e.wait(task.ID); got.Status != StatusInterrupted {
		t.Fatalf("status %s (%s), want interrupted", got.Status, got.Error)
	}
	if st, _ := e.st.Stats(context.Background()); st.Documents != 0 {
		t.Errorf("nothing should be stored, got %d documents", st.Documents)
	}
	if left := dirFiles(t, e.in.QueueDir()); len(left) != 2 {
		t.Fatalf("upload should still be queued: %v", left)
	}

	e.setCfg(func(c *Config) { c.LLM = nil })
	e.restart()
	if got := e.wait(task.ID); got.Status != StatusDone {
		t.Fatalf("after restart: %s %s", got.Status, got.Error)
	}
}

// The bug: when storing the unlocked PDF failed, the locked copy was
// already gone, and the file in the watched folder had been removed when
// it was set aside. Nothing was left.
func TestUnlockFailureKeepsLockedPDF(t *testing.T) {
	if err := ocr.CheckTools(); err != nil {
		t.Skip(err)
	}
	e := newEnv(t, nil)
	good := ocr.Config{Languages: "eng", DPI: 150, Jobs: 2, PSM: 3}
	e.setCfg(func(c *Config) {
		c.OCR = ocr.Config{Languages: "no-such-language", DPI: 150, Jobs: 1, PSM: 3, Mode: "always"}
	})
	task := e.submitAndWait(lockedSample(t, e.dir))
	if task.Status != StatusPassword {
		t.Fatalf("status %s", task.Status)
	}

	next, err := e.in.Unlock(e.ctx, task.ID, "geheim")
	if err != nil {
		t.Fatal(err)
	}
	if got := e.wait(next.ID); got.Status != StatusFailed {
		t.Fatalf("storing should fail here, got %s", got.Status)
	}
	old, _ := e.in.Task(task.ID)
	if old.Status != StatusPassword || !strings.Contains(old.Note, "couldn't be added") {
		t.Errorf("should wait for its password again with a note, got %s %q", old.Status, old.Note)
	}
	if files := dirFiles(t, e.in.LockedDir()); len(files) != 2 {
		t.Fatalf("locked copy is gone: %v", files)
	}

	// Fixed (here: OCR works again), it can be unlocked once more.
	e.setCfg(func(c *Config) { c.OCR = good })
	next, err = e.in.Unlock(e.ctx, task.ID, "geheim")
	if err != nil {
		t.Fatal(err)
	}
	if got := e.wait(next.ID); got.Status != StatusDone {
		t.Fatalf("second try: %s %s", got.Status, got.Error)
	}
	if files := dirFiles(t, e.in.LockedDir()); len(files) != 0 {
		t.Errorf("locked copy should be gone once stored: %v", files)
	}
}

func TestUnlockOnlyOnce(t *testing.T) {
	e := newEnv(t, nil)
	task := e.submitAndWait(lockedSample(t, e.dir))
	// Simulate a click being processed: the task is claimed.
	if _, err := e.in.Unlock(e.ctx, task.ID, "falsch"); err == nil {
		t.Fatal("wrong password accepted")
	}
	if got, _ := e.in.Task(task.ID); got.Status != StatusPassword {
		t.Errorf("a wrong password should leave it waiting, got %s", got.Status)
	}
}

func TestRelocateIsAllOrNothing(t *testing.T) {
	e := newEnv(t, nil)
	d := e.add("Brief.txt", insurance)
	// The searchable PDF can't be moved (here: it doesn't exist).
	if err := e.st.SetPaths(e.ctx, d.ID, d.Path, "none/2026/missing.pdf"); err != nil {
		t.Fatal(err)
	}
	title := "Neuer Titel"
	e.st.UpdateDocuments(e.ctx, []int64{d.ID}, store.DocUpdate{Title: &title})
	if err := e.in.Relocate(e.ctx, d.ID); err == nil {
		t.Fatal("relocate should fail")
	}
	after, _ := e.st.GetDocument(e.ctx, d.ID)
	if after.Path != d.Path {
		t.Errorf("database changed: %q -> %q", d.Path, after.Path)
	}
	if _, err := os.Stat(filepath.Join(e.in.OriginalsDir(), d.Path)); err != nil {
		t.Errorf("original wasn't moved back: %v (files: %v)", err, dirFiles(t, e.in.OriginalsDir()))
	}
}

func TestCheckRepairs(t *testing.T) {
	e := newEnv(t, nil)
	moved := e.add("a.txt", insurance)
	unplaced := e.add("b.txt", stromBill)
	noArchive := e.add("c.txt", stromBill2)
	orig := e.in.OriginalsDir()

	// Crash after moving a file, before the database was told.
	os.Rename(filepath.Join(orig, moved.Path), filepath.Join(orig, "elsewhere.txt"))
	// Crash between storing the document and placing its file.
	os.Remove(filepath.Join(orig, unplaced.Path))
	e.st.SetPaths(e.ctx, unplaced.ID, "", "")
	// The searchable PDF went missing.
	e.st.SetPaths(e.ctx, noArchive.ID, noArchive.Path, "gone.pdf")
	// Debris: an unfinished copy and a file nobody knows.
	os.WriteFile(filepath.Join(orig, "x.pdf.tmp"), []byte("half"), 0o644)
	os.WriteFile(filepath.Join(orig, "stray.pdf"), []byte("?"), 0o644)

	dry, err := e.in.Check(e.ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(dry.Fixed) != 4 || len(dry.Problems) != 1 {
		t.Errorf("report: fixed %q, problems %q", dry.Fixed, dry.Problems)
	}
	if _, err := os.Stat(filepath.Join(orig, "x.pdf.tmp")); err != nil {
		t.Error("a dry run must not change anything")
	}

	rep, err := e.in.Check(e.ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Problems) != 1 || !strings.Contains(rep.Problems[0], "stray.pdf") {
		t.Errorf("problems: %q", rep.Problems)
	}
	if d, _ := e.st.GetDocument(e.ctx, moved.ID); d.Path != "elsewhere.txt" {
		t.Errorf("moved original not found again: %q", d.Path)
	}
	if _, err := e.st.GetDocument(e.ctx, unplaced.ID); err == nil {
		t.Error("document without a file should be removed so it can be added again")
	}
	if _, err := os.Stat(filepath.Join(orig, "stray.pdf")); err != nil {
		t.Error("unknown files must never be deleted")
	}
	if _, err := os.Stat(filepath.Join(orig, "x.pdf.tmp")); !os.IsNotExist(err) {
		t.Error("unfinished copy not removed")
	}
	// The missing searchable PDF is cleared and the document read again.
	deadline := time.Now().Add(10 * time.Second)
	for {
		d, _ := e.st.GetDocument(e.ctx, noArchive.ID)
		if d.ArchivePath == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("archive path still %q", d.ArchivePath)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if again, _ := e.in.Check(e.ctx, false); len(again.Fixed) != 0 {
		t.Errorf("second check still finds things to fix: %q", again.Fixed)
	}
}

func TestCopyFileOverStaleTmp(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "out", "dst.pdf")
	os.WriteFile(src, []byte("new"), 0o644)
	os.MkdirAll(filepath.Dir(dst), 0o755)
	os.WriteFile(dst+".tmp", []byte("left over from a crash"), 0o644)
	if err := copyFile(src, dst); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "new" {
		t.Errorf("got %q", b)
	}
}
