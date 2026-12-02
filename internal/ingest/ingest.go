// Package ingest runs the consumption pipeline: dedupe, OCR, classify, store.
package ingest

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"paperfull/internal/classify"
	"paperfull/internal/llm"
	"paperfull/internal/ocr"
	"paperfull/internal/store"
)

type Config struct {
	DataDir        string
	FilenameFormat string
	OCR            ocr.Config
	Workers        int
	DayFirst       bool
	// LLM, if set, is asked for sender, type, title and date of new documents.
	LLM *llm.Client
}

// Options let the caller preset metadata; set fields override the classifier.
type Options struct {
	Title           string
	Created         string
	CorrespondentID *int64
	DocumentTypeID  *int64
	TagIDs          []int64
	Source          string // "folder", "upload", … shown to the user
}

const (
	StatusQueued     = "queued"
	StatusProcessing = "processing"
	StatusDone       = "done"
	StatusFailed     = "failed"
	StatusDuplicate  = "duplicate"
	// StatusInterrupted: paperfull stopped while working on it. The file is
	// left where it was and tried again on the next start.
	StatusInterrupted = "interrupted"
)

type Task struct {
	ID         string     `json:"id"`
	File       string     `json:"file"`
	Source     string     `json:"source,omitempty"`
	Status     string     `json:"status"`
	Error      string     `json:"error,omitempty"`
	Note       string     `json:"note,omitempty"` // extra information for the user
	DocumentID int64      `json:"document_id,omitempty"`
	Queued     time.Time  `json:"queued"`
	Finished   *time.Time `json:"finished,omitempty"`

	path       string
	checksum   string // set for locked PDFs, to spot the same file twice
	opts       Options
	reprocess  int64
	onFinished func(Task)
	done       chan struct{}
}

type Ingester struct {
	cfg   Config
	store *store.Store
	cls   *classify.Classifier
	log   *slog.Logger
	queue chan *Task

	mu    sync.Mutex
	tasks map[string]*Task
	order []string

	fileMu sync.Mutex   // guards moves inside the data dir
	cfgMu  sync.RWMutex // guards the parts of cfg that Reconfigure changes
	ai     aiGate       // one AI request at a time

	sameMu    sync.Mutex
	sameCache map[string]string // sameAs answers

	// OnTask, if set, is called whenever a task changes state.
	OnTask func(Task)
}

func New(cfg Config, s *store.Store, cls *classify.Classifier, log *slog.Logger) (*Ingester, error) {
	for _, d := range []string{"originals", "archive", "thumbs", "tmp", "locked", "queue"} {
		if err := os.MkdirAll(filepath.Join(cfg.DataDir, d), 0o755); err != nil {
			return nil, err
		}
	}

	in := &Ingester{
		cfg: cfg, store: s, cls: cls, log: log,
		queue: make(chan *Task, 10000),
		tasks: map[string]*Task{},
	}
	in.restoreLocked()
	in.restoreQueued()
	return in, nil
}

// ClearTmp empties tmp/. Call it once on start, before Run: whatever is
// there is left over from a previous run (work folders of interrupted jobs,
// copies whose source is kept elsewhere).
func (in *Ingester) ClearTmp() {
	ents, _ := os.ReadDir(in.TmpDir())
	for _, e := range ents {
		os.RemoveAll(filepath.Join(in.TmpDir(), e.Name()))
	}
}

// Reconfigure changes OCR languages, date order and the AI model while
// paperfull runs. Jobs already running finish with the old settings.
func (in *Ingester) Reconfigure(languages string, dayFirst bool, ai *llm.Client) {
	in.cfgMu.Lock()
	defer in.cfgMu.Unlock()
	in.cfg.OCR.Languages, in.cfg.DayFirst, in.cfg.LLM = languages, dayFirst, ai
}

// conf is a consistent copy of the settings for one job.
func (in *Ingester) conf() Config {
	in.cfgMu.RLock()
	defer in.cfgMu.RUnlock()
	return in.cfg
}

func (in *Ingester) OriginalsDir() string { return filepath.Join(in.cfg.DataDir, "originals") }
func (in *Ingester) ArchiveDir() string   { return filepath.Join(in.cfg.DataDir, "archive") }
func (in *Ingester) TmpDir() string       { return filepath.Join(in.cfg.DataDir, "tmp") }
func (in *Ingester) ThumbPath(id int64) string {
	return filepath.Join(in.cfg.DataDir, "thumbs", fmt.Sprintf("%d.jpg", id))
}

// Run starts the worker pool and blocks until ctx is done.
func (in *Ingester) Run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		in.retryAILoop(ctx)
	}()
	for i := 0; i < max(in.cfg.Workers, 1); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case t := <-in.queue:
					if ctx.Err() != nil {
						return // stopping; it's still queued on disk or in the folder
					}
					in.runTask(ctx, t)
					// Page images can be large; give the memory back between jobs.
					debug.FreeOSMemory()
				}
			}
		}()
	}
	wg.Wait()
}

func newID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (in *Ingester) enqueue(t *Task) *Task {
	if t.ID == "" {
		t.ID = newID()
	}
	t.Status, t.Queued, t.done = StatusQueued, time.Now(), make(chan struct{})
	in.mu.Lock()
	in.tasks[t.ID] = t
	in.order = append(in.order, t.ID)
	// Forget old finished tasks, but never one that still needs something.
	for len(in.order) > 1000 {
		i := slices.IndexFunc(in.order, func(id string) bool {
			switch in.tasks[id].Status {
			case StatusQueued, StatusProcessing, StatusPassword, StatusUnlocked:
				return false
			}
			return true
		})
		if i < 0 {
			break
		}
		delete(in.tasks, in.order[i])
		in.order = slices.Delete(in.order, i, i+1)
	}
	in.mu.Unlock()
	in.notify(t)
	in.queue <- t
	return t
}

func (in *Ingester) notify(t *Task) {
	if in.OnTask != nil {
		in.OnTask(in.snapshot(t))
	}
}

// Submit queues a file for consumption. onFinished (optional) runs after the
// task ends and is where the caller cleans up the source file.
func (in *Ingester) Submit(path, name string, opts Options, onFinished func(Task)) Task {
	return in.snapshot(in.enqueue(&Task{File: name, Source: opts.Source, path: path, opts: opts, onFinished: onFinished}))
}

// Reprocess re-runs OCR on a stored document, keeping its metadata.
func (in *Ingester) Reprocess(id int64) Task {
	return in.snapshot(in.enqueue(&Task{File: fmt.Sprintf("document #%d", id), Source: "reprocess", reprocess: id}))
}

func (in *Ingester) snapshot(t *Task) Task {
	in.mu.Lock()
	defer in.mu.Unlock()
	c := *t
	return c
}

func (in *Ingester) Task(id string) (Task, bool) {
	in.mu.Lock()
	t, ok := in.tasks[id]
	in.mu.Unlock()
	if !ok {
		return Task{}, false
	}
	return in.snapshot(t), true
}

// Wait blocks until the task finishes or ctx ends.
func (in *Ingester) Wait(ctx context.Context, id string) (Task, bool) {
	in.mu.Lock()
	t, ok := in.tasks[id]
	in.mu.Unlock()
	if !ok {
		return Task{}, false
	}
	select {
	case <-t.done:
	case <-ctx.Done():
	}
	return in.snapshot(t), true
}

// Tasks returns the most recent tasks, newest first.
func (in *Ingester) Tasks(limit int) []Task {
	in.mu.Lock()
	defer in.mu.Unlock()
	var out []Task
	for i := len(in.order) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, *in.tasks[in.order[i]])
	}
	return out
}

func (in *Ingester) setStatus(t *Task, status string, err error, docID int64) {
	in.mu.Lock()
	t.Status = status
	if err != nil {
		t.Error = err.Error()
	}
	if docID != 0 {
		t.DocumentID = docID
	}
	if status != StatusProcessing {
		now := time.Now()
		t.Finished = &now
	}
	in.mu.Unlock()
	in.notify(t)
}

func (in *Ingester) runTask(ctx context.Context, t *Task) {
	in.setStatus(t, StatusProcessing, nil, 0)
	start := time.Now()
	var id int64
	var err error
	if t.reprocess != 0 {
		id, err = t.reprocess, in.reprocess(ctx, t.reprocess)
	} else {
		id, err = in.consume(ctx, t)
	}
	var dup *DuplicateError
	switch {
	case err != nil && ctx.Err() != nil:
		// Shutting down. Leave the source alone so it's picked up again.
		in.setStatus(t, StatusInterrupted, err, 0)
		in.log.Info("stopped before finishing, will try again on the next start", "file", t.File)
		close(t.done)
		return
	case errors.As(err, &LockedError{}):
		in.setStatus(t, StatusPassword, err, 0)
		in.log.Warn("PDF needs a password, waiting", "file", t.File)
	case errors.As(err, &dup):
		in.setStatus(t, StatusDuplicate, err, dup.ExistingID)
		in.log.Warn("duplicate skipped", "file", t.File, "existing", dup.ExistingID)
	case err != nil:
		in.setStatus(t, StatusFailed, err, 0)
		in.log.Error("consume failed", "file", t.File, "err", err)
	default:
		in.setStatus(t, StatusDone, nil, id)
		in.log.Info("document stored", "file", t.File, "id", id, "took", time.Since(start).Round(time.Millisecond))
	}
	if t.onFinished != nil {
		t.onFinished(in.snapshot(t))
	}
	close(t.done)
}

type DuplicateError struct {
	ExistingID int64
	InTrash    bool
}

func (e *DuplicateError) Error() string {
	if e.InTrash {
		return fmt.Sprintf("this is document #%d, which is in the trash; restore it from there", e.ExistingID)
	}
	return fmt.Sprintf("duplicate of document #%d", e.ExistingID)
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (in *Ingester) consume(ctx context.Context, t *Task) (int64, error) {
	sum, err := sha256File(t.path)
	if err != nil {
		return 0, err
	}
	if id, trashed, ok, err := in.store.DocumentByChecksum(ctx, sum); err != nil {
		return 0, err
	} else if ok {
		return 0, &DuplicateError{ExistingID: id, InTrash: trashed}
	}
	mime, err := ocr.DetectMime(t.path)
	if err != nil {
		return 0, err
	}
	if !ocr.Supported(mime) {
		return 0, fmt.Errorf("%w: %s", ocr.ErrUnsupported, mime)
	}

	work, err := os.MkdirTemp(in.TmpDir(), "job-")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(work)

	cfg := in.conf()
	res, err := ocr.Process(ctx, cfg.OCR, t.path, work)
	if errors.Is(err, ocr.ErrPasswordRequired) {
		return 0, in.park(t, sum)
	}
	if err != nil {
		return 0, err
	}
	if res.Warning != "" {
		in.log.Warn(res.Warning)
	}

	pred, err := in.cls.Classify(ctx, res.Text)
	if err != nil {
		return 0, err
	}
	o := t.opts

	// Ask the language model, if configured. It actually reads the letter, so
	// it beats a weak learned guess. Explicit rules and strong learned matches
	// (several similar reviewed documents agreeing) still win. A sender or
	// type that doesn't exist yet is only suggested, so nothing is created
	// behind the user's back.
	var ai llm.Suggestion
	var newSender, newType string
	aiFailed := false
	if cfg.LLM != nil {
		var sid, tid *int64
		var aerr error
		ai, sid, tid, aerr = in.aiSuggest(ctx, cfg.LLM, res.Text, false)
		if aerr != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			aiFailed = true
			in.log.Warn("AI suggestion failed, storing it now and asking again later", "file", t.File, "err", aerr)
		} else {
			if ai.Sender != "" && o.CorrespondentID == nil && !classify.Strong(pred.CorrespondentFrom) {
				if sid == nil || pred.CorrespondentID == nil || *sid != *pred.CorrespondentID {
					// Different sender than guessed: type and tags have to come
					// from that sender's documents, not the wrong one's.
					if pred, err = in.cls.ClassifyWith(ctx, res.Text, classify.Hint{SenderSet: true, CorrespondentID: sid}); err != nil {
						return 0, err
					}
				}
				if sid == nil {
					newSender = ai.Sender
				}
			}
			if ai.Type != "" && o.DocumentTypeID == nil && !classify.Strong(pred.DocumentTypeFrom) {
				pred.DocumentTypeID = tid
				if tid == nil {
					newType = ai.Type
				}
			}
		}
	}
	if o.CorrespondentID != nil {
		pred.CorrespondentID, newSender = o.CorrespondentID, ""
	}
	if o.DocumentTypeID != nil {
		pred.DocumentTypeID, newType = o.DocumentTypeID, ""
	}
	tags := append([]int64{}, pred.TagIDs...)
	tags = append(tags, o.TagIDs...)

	created := o.Created
	if created == "" {
		created = ai.Date
	}
	if created == "" {
		created = classify.FindDate(res.Text, cfg.DayFirst)
	}
	if created == "" {
		created = in.fileDate(ctx, t.path, t.File)
	}
	// The AI read the letter; its title beats the file name, which is
	// usually what a scanner made up. A title given on upload wins.
	title := strings.TrimSpace(o.Title)
	if title == "" {
		title = ai.Title
	}
	if title == "" {
		title = in.guessTitle(ctx, t.File, res.Text, pred)
	}

	retry := ""
	if aiFailed {
		// What the AI would have been allowed to decide, and what was used
		// instead, so a later answer only replaces our own guesses.
		b, _ := json.Marshal(aiRetry{
			Sender: o.CorrespondentID == nil && !classify.Strong(pred.CorrespondentFrom), SenderWas: pred.CorrespondentID,
			Type: o.DocumentTypeID == nil && !classify.Strong(pred.DocumentTypeFrom), TypeWas: pred.DocumentTypeID,
			Title: strings.TrimSpace(o.Title) == "", TitleWas: title,
			Date: o.Created == "", DateWas: created,
		})
		retry = string(b)
	}
	id, err := in.store.InsertDocument(ctx, store.NewDocument{
		Title: title, Content: res.Text, Created: created, Checksum: sum,
		OriginalName: t.File, Mime: res.Mime, Pages: res.Pages, Inbox: true,
		CorrespondentID: pred.CorrespondentID, DocumentTypeID: pred.DocumentTypeID, TagIDs: tags,
		SuggestedSender: newSender, SuggestedType: newType, AIRetry: retry,
	})
	if err != nil {
		return 0, err
	}
	// The document is in the database now; finish placing its files even if
	// paperfull is being stopped, so the two don't disagree.
	if err := in.placeNew(context.WithoutCancel(ctx), id, t.path, res.ArchivePath); err != nil {
		in.store.DeleteDocument(context.WithoutCancel(ctx), id)
		return 0, fmt.Errorf("storing files: %w", err)
	}
	return id, nil
}

func (in *Ingester) placeNew(ctx context.Context, id int64, src, archive string) error {
	d, err := in.store.GetDocument(ctx, id)
	if err != nil {
		return err
	}
	in.fileMu.Lock()
	defer in.fileMu.Unlock()
	base := in.renderPath(d)
	ext := strings.ToLower(filepath.Ext(d.OriginalName))
	if ext == "" || len(ext) > 6 {
		ext = ocr.ExtFor(d.Mime)
	}
	rel := uniquePath(in.OriginalsDir(), base, ext, "")
	if err := copyFile(src, filepath.Join(in.OriginalsDir(), rel)); err != nil {
		return err
	}
	arel := ""
	if archive != "" {
		arel = uniquePath(in.ArchiveDir(), base, ".pdf", "")
		if err := moveFile(archive, filepath.Join(in.ArchiveDir(), arel)); err != nil {
			os.Remove(filepath.Join(in.OriginalsDir(), rel))
			return err
		}
	}
	if err := in.store.SetPaths(ctx, id, rel, arel); err != nil {
		removeAndPrune(in.OriginalsDir(), rel)
		if arel != "" {
			removeAndPrune(in.ArchiveDir(), arel)
		}
		return err
	}
	in.makeThumb(ctx, id, rel, arel, d.Mime)
	return nil
}

func (in *Ingester) makeThumb(ctx context.Context, id int64, rel, arel, mime string) {
	pdf := ""
	switch {
	case arel != "":
		pdf = filepath.Join(in.ArchiveDir(), arel)
	case mime == "application/pdf":
		pdf = filepath.Join(in.OriginalsDir(), rel)
	default:
		os.Remove(in.ThumbPath(id))
		return
	}
	if err := ocr.Thumbnail(ctx, pdf, in.ThumbPath(id)); err != nil {
		in.log.Warn("thumbnail failed", "id", id, "err", err)
	}
}

func (in *Ingester) reprocess(ctx context.Context, id int64) error {
	d, err := in.store.GetDocument(ctx, id)
	if err != nil {
		return err
	}
	if d.Deleted != "" {
		return errors.New("this document is in the trash; restore it first")
	}
	work, err := os.MkdirTemp(in.TmpDir(), "job-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	res, err := ocr.Process(ctx, in.conf().OCR, filepath.Join(in.OriginalsDir(), d.Path), work)
	if err != nil {
		return err
	}
	if res.Warning != "" {
		in.log.Warn(res.Warning)
	}
	in.fileMu.Lock()
	defer in.fileMu.Unlock()
	// Its files may have been renamed while OCR ran.
	if d, err = in.store.GetDocument(ctx, id); err != nil {
		return err
	}
	arel := d.ArchivePath
	if res.ArchivePath != "" {
		if arel == "" {
			arel = uniquePath(in.ArchiveDir(), in.renderPath(d), ".pdf", "")
		}
		if err := moveFile(res.ArchivePath, filepath.Join(in.ArchiveDir(), arel)); err != nil {
			return err
		}
	} else if arel != "" {
		removeAndPrune(in.ArchiveDir(), arel)
		arel = ""
	}
	if err := in.store.SetContent(ctx, id, res.Text, res.Pages, arel); err != nil {
		return err
	}
	in.makeThumb(ctx, id, d.Path, arel, d.Mime)
	return nil
}

// Relocate moves a document's files to match the filename format after its
// metadata changed. Either both files move and the database follows, or
// nothing changes.
func (in *Ingester) Relocate(ctx context.Context, id int64) error {
	in.fileMu.Lock()
	defer in.fileMu.Unlock()
	d, err := in.store.GetDocument(ctx, id)
	if err != nil {
		return err
	}
	if d.Path == "" || d.Deleted != "" {
		return nil // not placed yet (Check deals with it), or in the trash
	}
	type move struct{ root, from, to string }
	var done []move
	undo := func() {
		for i := len(done) - 1; i >= 0; i-- {
			m := done[i]
			if err := moveFile(filepath.Join(m.root, m.to), filepath.Join(m.root, m.from)); err != nil {
				in.log.Error("moving file back", "from", m.to, "to", m.from, "err", err)
				continue
			}
			pruneDirs(m.root, filepath.Dir(m.to))
		}
	}
	do := func(root, from, to string) error {
		if from == to {
			return nil
		}
		if err := moveFile(filepath.Join(root, from), filepath.Join(root, to)); err != nil {
			return err
		}
		done = append(done, move{root, from, to})
		return nil
	}
	base := in.renderPath(d)
	rel := uniquePath(in.OriginalsDir(), base, filepath.Ext(d.Path), d.Path)
	if err := do(in.OriginalsDir(), d.Path, rel); err != nil {
		return err
	}
	arel := d.ArchivePath
	if arel != "" {
		arel = uniquePath(in.ArchiveDir(), base, ".pdf", d.ArchivePath)
		if err := do(in.ArchiveDir(), d.ArchivePath, arel); err != nil {
			undo()
			return err
		}
	}
	if len(done) == 0 {
		return nil
	}
	// Not the request's context: a closed browser tab mustn't leave the
	// files moved and the database pointing at the old place.
	if err := in.store.SetPaths(context.WithoutCancel(ctx), id, rel, arel); err != nil {
		undo()
		return err
	}
	for _, m := range done {
		pruneDirs(m.root, filepath.Dir(m.from))
	}
	return nil
}

// AIEnabled reports whether a language model is configured.
func (in *Ingester) AIEnabled() bool { return in.conf().LLM != nil }

// AISuggest asks the language model about a document and maps its answer
// onto existing senders and types. senderID/typeID are set when the
// suggestion matches something that already exists; the names in s are
// then replaced by the existing spelling.
func (in *Ingester) AISuggest(ctx context.Context, text string) (s llm.Suggestion, senderID, typeID *int64, err error) {
	return in.aiSuggest(ctx, in.conf().LLM, text, true)
}

// aiSuggest asks the model. urgent requests (someone is waiting for the
// answer on screen) go ahead of background ones.
func (in *Ingester) aiSuggest(ctx context.Context, model *llm.Client, text string, urgent bool) (s llm.Suggestion, senderID, typeID *int64, err error) {
	if model == nil {
		return s, nil, nil, errors.New("no AI model configured")
	}
	if err := in.ai.acquire(ctx, urgent); err != nil {
		return s, nil, nil, err
	}
	defer in.ai.release()
	names := func(k store.Kind) []string {
		es, _ := in.store.ListEntities(ctx, k)
		out := make([]string, len(es))
		for i, e := range es {
			out[i] = e.Name
		}
		return out
	}
	start := time.Now()
	s, err = model.Suggest(ctx, text, names(store.KindCorrespondent))
	if err != nil {
		return s, nil, nil, err
	}
	in.log.Info("AI suggestion", "sender", s.Sender, "type", s.Type, "title", s.Title, "date", s.Date, "took", time.Since(start).Round(time.Millisecond))
	if d, why := classify.CheckDate(text, s.Date, in.conf().DayFirst); why != "" {
		// A date of birth, a due date, or one it made up although the
		// letter says when it was written.
		in.log.Info("not using the AI's date", "date", s.Date, "why", why, "instead", d)
		s.Date = d
	}
	s.Title = in.specificTitle(s.Title, s.Type, s.Date, text)
	if s.Sender != "" {
		if e, ok := in.store.FindSimilarEntity(ctx, store.KindCorrespondent, s.Sender); ok {
			s.Sender, senderID = e.Name, &e.ID
		} else if e, ok := in.sameAs(ctx, model, store.KindCorrespondent, s.Sender); ok {
			s.Sender, senderID = e.Name, &e.ID
		}
	}
	if s.Type != "" {
		if e, ok := in.store.FindSimilarType(ctx, s.Type); ok {
			s.Type, typeID = e.Name, &e.ID
		} else if e, ok := in.sameAs(ctx, model, store.KindDocumentType, s.Type); ok {
			s.Type, typeID = e.Name, &e.ID
		}
	}
	return s, senderID, typeID, nil
}

// sameAs asks the model whether a new sender or type means one that
// exists ("Gehaltsmitteilung" is the "Gehaltsabrechnung" you have), so the
// list doesn't fill up with doubles. Answers are remembered until the list
// changes. Failing is fine: then it's suggested as a new one.
func (in *Ingester) sameAs(ctx context.Context, model *llm.Client, k store.Kind, name string) (*store.Entity, bool) {
	es, err := in.store.ListEntities(ctx, k)
	if err != nil || len(es) == 0 {
		return nil, false
	}
	names := make([]string, len(es))
	for i, e := range es {
		names[i] = e.Name
	}
	what := llm.AskType
	if k == store.KindCorrespondent {
		what = llm.AskSender
	}
	key := what + "\x00" + store.NormalizeName(name) + "\x00" + strings.Join(names, "\x01")
	in.sameMu.Lock()
	match, known := in.sameCache[key]
	in.sameMu.Unlock()
	if !known {
		start := time.Now()
		if match, err = model.SameAs(ctx, what, name, names); err != nil {
			in.log.Warn("asking the AI whether it's a known "+k.Singular(), "name", name, "err", err)
			return nil, false
		}
		in.log.Info("AI compared with known "+string(k), "new", name, "same as", match, "took", time.Since(start).Round(time.Millisecond))
		in.sameMu.Lock()
		if in.sameCache == nil || len(in.sameCache) > 1000 {
			in.sameCache = map[string]string{}
		}
		in.sameCache[key] = match
		in.sameMu.Unlock()
	}
	if match == "" {
		return nil, false
	}
	for i := range es {
		if es[i].Name == match {
			return &es[i], true
		}
	}
	return nil, false
}

var junkName = regexp.MustCompile(`(?i)^(scan|scanned|img|image|dsc|pxl|doc|document|dokument|file|untitled|page|seite|brn[0-9a-f]+)?[\s_\-.]*[\d\s_\-.]*$`)

// monthNames by OCR language, for titles.
var monthNames = map[string][12]string{
	"deu": {"Januar", "Februar", "März", "April", "Mai", "Juni", "Juli", "August", "September", "Oktober", "November", "Dezember"},
	"eng": {"January", "February", "March", "April", "May", "June", "July", "August", "September", "October", "November", "December"},
	"fra": {"janvier", "février", "mars", "avril", "mai", "juin", "juillet", "août", "septembre", "octobre", "novembre", "décembre"},
	"spa": {"enero", "febrero", "marzo", "abril", "mayo", "junio", "julio", "agosto", "septiembre", "octubre", "noviembre", "diciembre"},
	"ita": {"gennaio", "febbraio", "marzo", "aprile", "maggio", "giugno", "luglio", "agosto", "settembre", "ottobre", "novembre", "dicembre"},
	"nld": {"januari", "februari", "maart", "april", "mei", "juni", "juli", "augustus", "september", "oktober", "november", "december"},
}

// namesMonth reports whether a title names a month ("Februar", "July").
func namesMonth(title string) bool {
	for _, w := range strings.Fields(strings.ToLower(title)) {
		w = strings.Trim(w, ".,;:()")
		for _, names := range monthNames {
			for _, m := range names {
				if w == strings.ToLower(m) {
					return true
				}
			}
		}
	}
	return false
}

// specificTitle makes a title that is only the type ("Rechnung") tell
// documents apart: "Rechnung März 2023". Small models often answer that way.
// A title that names a month but no year ("Gehaltsmitteilung für
// Februar") gets the year.
func (in *Ingester) specificTitle(title, typ, date, text string) string {
	t := store.NormalizeName(title)
	if t == "" || strings.ContainsAny(t, "0123456789") {
		return title
	}
	onlyType := t == store.NormalizeName(typ) || !strings.Contains(t, " ")
	if !onlyType && !namesMonth(title) {
		return title
	}
	if date == "" {
		date = classify.FindDate(text, in.conf().DayFirst)
	}
	d, err := time.Parse("2006-01-02", date)
	if err != nil {
		return title
	}
	if !onlyType {
		return fmt.Sprintf("%s %d", title, d.Year())
	}
	lang, _, _ := strings.Cut(in.conf().OCR.Languages, "+")
	names, ok := monthNames[lang]
	if !ok {
		names = monthNames["eng"]
	}
	return fmt.Sprintf("%s %s %d", title, names[d.Month()-1], d.Year())
}

// fileDate is the date for a document whose text has none: one in the file
// name, else when the scanner made the PDF (unless its clock was reset),
// else when the file was last changed, else today.
func (in *Ingester) fileDate(ctx context.Context, path, name string) string {
	if d := classify.DateInName(name); d != "" {
		return d
	}
	if t, ok := ocr.PDFCreated(ctx, path); ok && classify.DeviceClockOK(t) {
		return t.Format("2006-01-02")
	}
	if fi, err := os.Stat(path); err == nil && classify.DeviceClockOK(fi.ModTime()) {
		return fi.ModTime().Format("2006-01-02")
	}
	return time.Now().Format("2006-01-02")
}

// fileTitle is the title a file name gives: "Fahrrad_Reparatur.pdf" is
// "Fahrrad Reparatur".
func fileTitle(file string) string {
	name := strings.TrimSuffix(filepath.Base(file), filepath.Ext(file))
	return strings.TrimSpace(strings.NewReplacer("_", " ").Replace(name))
}

func (in *Ingester) guessTitle(ctx context.Context, file, text string, p classify.Prediction) string {
	name := fileTitle(file)
	if name != "" && !junkName.MatchString(name) {
		return name
	}
	var parts []string
	if p.DocumentTypeID != nil {
		if e, err := in.store.GetEntity(ctx, store.KindDocumentType, *p.DocumentTypeID); err == nil {
			parts = append(parts, e.Name)
		}
	}
	if p.CorrespondentID != nil {
		if e, err := in.store.GetEntity(ctx, store.KindCorrespondent, *p.CorrespondentID); err == nil {
			parts = append(parts, e.Name)
		}
	}
	if len(parts) > 0 {
		return strings.Join(parts, " ")
	}
	for _, line := range strings.Split(text, "\n") {
		line = strings.Join(strings.Fields(line), " ")
		letters := 0
		for _, r := range line {
			if unicode.IsLetter(r) {
				letters++
			}
		}
		if letters >= 4 {
			if r := []rune(line); len(r) > 80 {
				line = string(r[:80])
			}
			return line
		}
	}
	if name != "" {
		return name
	}
	return "Untitled"
}
