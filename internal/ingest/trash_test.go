package ingest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"paperfull/internal/store"
)

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func TestTrashAndRestore(t *testing.T) {
	e := newEnv(t, nil)
	d := e.add("Brief.txt", insurance)
	orig := filepath.Join(e.in.OriginalsDir(), d.Path)

	if err := e.in.Trash(e.ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	trashed, _ := e.st.GetDocument(e.ctx, d.ID)
	if trashed.Deleted == "" || exists(orig) || !exists(e.in.FilePath(true, false, trashed.Path)) {
		t.Fatalf("not in the trash: deleted=%q, files %v", trashed.Deleted, dirFiles(t, e.in.cfg.DataDir))
	}
	if res, _ := e.st.Search(e.ctx, store.SearchOptions{Query: "Hausrat"}); res.Total != 0 {
		t.Error("trashed documents shouldn't be found")
	}
	if res, _ := e.st.Search(e.ctx, store.SearchOptions{Query: "Hausrat", Trash: true}); res.Total != 1 {
		t.Error("the trash should be searchable")
	}
	if st, _ := e.st.Stats(e.ctx); st.Documents != 0 || st.Trash != 1 {
		t.Errorf("stats: %+v", st)
	}

	// The same file again: not silently a duplicate of something invisible.
	p := filepath.Join(e.dir, "again.txt")
	os.WriteFile(p, []byte(insurance), 0o644)
	task := e.in.Submit(p, "again.txt", Options{}, nil)
	if got := e.wait(task.ID); got.Status != StatusDuplicate || !strings.Contains(got.Error, "trash") {
		t.Errorf("re-adding a trashed file: %s %q", got.Status, got.Error)
	}

	if err := e.in.Restore(e.ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	back, _ := e.st.GetDocument(e.ctx, d.ID)
	if back.Deleted != "" || !exists(filepath.Join(e.in.OriginalsDir(), back.Path)) {
		t.Errorf("not restored: %q, files %v", back.Deleted, dirFiles(t, e.in.cfg.DataDir))
	}
	if left := dirFiles(t, e.in.TrashDir()); len(left) != 0 {
		t.Errorf("trash not empty: %v", left)
	}
}

func TestTrashNameClash(t *testing.T) {
	e := newEnv(t, nil)
	a := e.add("Brief.txt", insurance)
	e.in.Trash(e.ctx, a.ID)
	// A new document gets the same name, and goes to the trash too.
	b := e.add("Brief.txt", strings.Replace(insurance, "Hausrat", "Haftpflicht", 1))
	if err := e.in.Trash(e.ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{a.ID, b.ID} {
		if err := e.in.Restore(e.ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	da, _ := e.st.GetDocument(e.ctx, a.ID)
	db, _ := e.st.GetDocument(e.ctx, b.ID)
	if da.Path == db.Path {
		t.Errorf("both restored to %q", da.Path)
	}
	for _, d := range []*store.Document{da, db} {
		if !exists(filepath.Join(e.in.OriginalsDir(), d.Path)) {
			t.Errorf("%q missing", d.Path)
		}
	}
}

func TestPurgeTrash(t *testing.T) {
	e := newEnv(t, nil)
	d := e.add("Brief.txt", insurance)
	e.in.Trash(e.ctx, d.ID)
	if n, err := e.in.PurgeTrash(e.ctx, 30*24*time.Hour); err != nil || n != 0 {
		t.Fatalf("purged %d (%v), nothing is old enough", n, err)
	}
	if n, err := e.in.EmptyTrash(e.ctx); err != nil || n != 1 {
		t.Fatalf("emptied %d (%v)", n, err)
	}
	if _, err := e.st.GetDocument(e.ctx, d.ID); err == nil {
		t.Error("document still there")
	}
	if left := dirFiles(t, e.in.TrashDir()); len(left) != 0 {
		t.Errorf("files left: %v", left)
	}
}

// A crash between moving the files to the trash and recording it: the
// next start finishes the job.
func TestCheckFinishesInterruptedTrash(t *testing.T) {
	e := newEnv(t, nil)
	d := e.add("Brief.txt", insurance)
	dst := e.in.FilePath(true, false, d.Path)
	os.MkdirAll(filepath.Dir(dst), 0o755)
	if err := os.Rename(filepath.Join(e.in.OriginalsDir(), d.Path), dst); err != nil {
		t.Fatal(err)
	}
	rep, err := e.in.Check(e.ctx, true)
	if err != nil || len(rep.Problems) != 0 {
		t.Fatalf("%v %q", err, rep.Problems)
	}
	if got, _ := e.st.GetDocument(e.ctx, d.ID); got.Deleted == "" {
		t.Error("should now be in the trash")
	}
	if again, _ := e.in.Check(e.ctx, false); len(again.Fixed)+len(again.Problems) != 0 {
		t.Errorf("still not in order: %q %q", again.Fixed, again.Problems)
	}
}

func TestFailedUploadIsKept(t *testing.T) {
	e := newEnv(t, nil)
	src := filepath.Join(e.dir, "upload-1")
	os.WriteFile(src, []byte("\x00\x01\x02 not a document"), 0o644)
	task, err := e.in.SubmitFile(src, "mystery.bin", Options{Source: "upload"})
	if err != nil {
		t.Fatal(err)
	}
	got := e.wait(task.ID)
	if got.Status != StatusFailed {
		t.Fatalf("status %s", got.Status)
	}
	kept := filepath.Join(e.in.FailedDir(), "mystery.bin")
	if !exists(kept) || !exists(kept+".err") {
		t.Errorf("not kept: %v", dirFiles(t, e.in.cfg.DataDir))
	}
	if !strings.Contains(got.Note, kept) {
		t.Errorf("note %q should say where it is", got.Note)
	}
	if left := dirFiles(t, e.in.QueueDir()); len(left) != 0 {
		t.Errorf("queue: %v", left)
	}
}
