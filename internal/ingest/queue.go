package ingest

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Uploads have no other copy on this machine, so they wait in data/queue/
// (the file plus a small JSON note) until they are stored. If paperfull
// stops first, they are queued again on the next start.

type queuedNote struct {
	File    string    `json:"file"`
	Options Options   `json:"options"`
	Queued  time.Time `json:"queued"`
}

func (in *Ingester) QueueDir() string { return filepath.Join(in.cfg.DataDir, "queue") }

func (in *Ingester) queuedPaths(id string) (file, note string) {
	return filepath.Join(in.QueueDir(), id), filepath.Join(in.QueueDir(), id+".json")
}

// SubmitFile takes over a file (it is moved into the data folder) and queues
// it. Unlike Submit, the file survives a restart until it is processed.
func (in *Ingester) SubmitFile(path, name string, opts Options) (Task, error) {
	id := newID()
	file, note := in.queuedPaths(id)
	b, _ := json.Marshal(queuedNote{File: name, Options: opts, Queued: time.Now()})
	// The note first: a note without its file is dropped on restart, a file
	// without its note would be an orphan nobody knows about.
	if err := writeFileSync(note, b); err != nil {
		return Task{}, fmt.Errorf("queueing %s: %w", name, err)
	}
	if err := moveFile(path, file); err != nil {
		os.Remove(note)
		return Task{}, fmt.Errorf("queueing %s: %w", name, err)
	}
	return in.snapshot(in.enqueue(in.queuedTask(id, name, opts))), nil
}

func (in *Ingester) queuedTask(id, name string, opts Options) *Task {
	file, note := in.queuedPaths(id)
	t := &Task{ID: id, File: name, Source: opts.Source, path: file, opts: opts}
	// Not called when interrupted, so the file stays for the next start.
	t.onFinished = func(done Task) {
		if done.Status == StatusFailed {
			// There may be no other copy of an upload: keep it.
			if dst, err := in.keepFailed(file, name, done.Error); err != nil {
				in.log.Error("keeping failed upload", "file", name, "err", err)
				return // leave it in the queue rather than lose it
			} else {
				in.mu.Lock()
				t.Note = "The file was kept in " + dst
				in.mu.Unlock()
				in.notify(t)
			}
		} else {
			os.Remove(file)
		}
		os.Remove(note)
	}
	return t
}

func (in *Ingester) FailedDir() string { return filepath.Join(in.cfg.DataDir, "failed") }

// keepFailed moves a file that couldn't be added to data/failed/, next to a
// .err note saying why, like the watched folder's .failed/.
func (in *Ingester) keepFailed(src, name, reason string) (string, error) {
	name = sanitize(filepath.Base(name))
	if name == "" {
		name = "upload"
	}
	ext := filepath.Ext(name)
	rel := uniquePath(in.FailedDir(), strings.TrimSuffix(name, ext), ext, "")
	dst := filepath.Join(in.FailedDir(), rel)
	if err := moveFile(src, dst); err != nil {
		return "", err
	}
	if err := os.WriteFile(dst+".err", []byte(reason+"\n"), 0o644); err != nil {
		in.log.Warn("writing note for failed upload", "err", err)
	}
	in.log.Warn("upload couldn't be added, kept it", "file", dst, "reason", reason)
	return dst, nil
}

// restoreQueued queues files that were waiting when paperfull last stopped.
func (in *Ingester) restoreQueued() {
	notes, _ := filepath.Glob(filepath.Join(in.QueueDir(), "*.json"))
	var restored []queuedNote
	var ids []string
	for _, note := range notes {
		id := strings.TrimSuffix(filepath.Base(note), ".json")
		file, _ := in.queuedPaths(id)
		b, err := os.ReadFile(note)
		var n queuedNote
		if err != nil || json.Unmarshal(b, &n) != nil {
			in.log.Warn("unreadable note in queue folder, skipping", "file", note)
			continue
		}
		if _, err := os.Stat(file); err != nil {
			os.Remove(note)
			continue
		}
		restored, ids = append(restored, n), append(ids, id)
	}
	// Oldest first, as they came in.
	idx := make([]int, len(restored))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return restored[idx[a]].Queued.Before(restored[idx[b]].Queued) })
	for _, i := range idx {
		in.enqueue(in.queuedTask(ids[i], restored[i].File, restored[i].Options))
	}
	if len(restored) > 0 {
		in.log.Info("uploads from the last run queued again", "count", len(restored))
	}
}

func writeFileSync(path string, b []byte) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
