package ingest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// Deleted documents go to the trash first: their files move to
// data/trash/originals and data/trash/archive (keeping their names), and
// they disappear from lists and searches. From there they can be restored,
// or deleted for good, by hand or after a while (PurgeTrash).

func (in *Ingester) TrashDir() string { return filepath.Join(in.cfg.DataDir, "trash") }

// roots returns the folders a document's original and searchable PDF are in.
func (in *Ingester) roots(trashed bool) (orig, arch string) {
	if trashed {
		return filepath.Join(in.TrashDir(), "originals"), filepath.Join(in.TrashDir(), "archive")
	}
	return in.OriginalsDir(), in.ArchiveDir()
}

// FilePath is where a document's original (or, with archive, its searchable
// PDF) is on disk, in the trash or not.
func (in *Ingester) FilePath(trashed, archive bool, rel string) string {
	orig, arch := in.roots(trashed)
	if archive {
		return filepath.Join(arch, rel)
	}
	return filepath.Join(orig, rel)
}

// moveDocFiles moves a document's files between the archive and the trash
// and records it. Either everything happens or nothing does.
func (in *Ingester) moveDocFiles(ctx context.Context, id int64, toTrash bool) error {
	in.fileMu.Lock()
	defer in.fileMu.Unlock()
	d, err := in.store.GetDocument(ctx, id)
	if err != nil {
		return err
	}
	if (d.Deleted != "") == toTrash {
		return nil
	}
	fromOrig, fromArch := in.roots(!toTrash)
	toOrig, toArch := in.roots(toTrash)
	base := in.renderPath(d) // back from the trash: named after the current details
	if toTrash && d.Path != "" {
		base = d.Path[:len(d.Path)-len(filepath.Ext(d.Path))]
	}

	type move struct{ from, to string }
	var done []move
	undo := func() {
		for i := len(done) - 1; i >= 0; i-- {
			if err := moveFile(done[i].to, done[i].from); err != nil {
				in.log.Error("moving file back", "file", done[i].to, "err", err)
			}
		}
	}
	rel, arel := "", ""
	if d.Path != "" {
		rel = uniquePath(toOrig, base, filepath.Ext(d.Path), "")
		if err := moveFile(filepath.Join(fromOrig, d.Path), filepath.Join(toOrig, rel)); err != nil {
			return err
		}
		done = append(done, move{filepath.Join(fromOrig, d.Path), filepath.Join(toOrig, rel)})
	}
	if d.ArchivePath != "" {
		arel = uniquePath(toArch, base, ".pdf", "")
		if err := moveFile(filepath.Join(fromArch, d.ArchivePath), filepath.Join(toArch, arel)); err != nil {
			undo()
			return err
		}
		done = append(done, move{filepath.Join(fromArch, d.ArchivePath), filepath.Join(toArch, arel)})
	}
	deleted := ""
	if toTrash {
		deleted = time.Now().UTC().Format(time.RFC3339)
	}
	if err := in.store.SetTrashed(context.WithoutCancel(ctx), id, deleted, rel, arel); err != nil {
		undo()
		return err
	}
	if d.Path != "" {
		pruneDirs(fromOrig, filepath.Dir(d.Path))
	}
	if d.ArchivePath != "" {
		pruneDirs(fromArch, filepath.Dir(d.ArchivePath))
	}
	return nil
}

// Trash moves a document to the trash.
func (in *Ingester) Trash(ctx context.Context, id int64) error { return in.moveDocFiles(ctx, id, true) }

// Restore brings a document back from the trash.
func (in *Ingester) Restore(ctx context.Context, id int64) error {
	return in.moveDocFiles(ctx, id, false)
}

// DeleteForever removes a document and its files, in the trash or not.
func (in *Ingester) DeleteForever(ctx context.Context, id int64) error {
	d, err := in.store.DeleteDocument(ctx, id)
	if err != nil {
		return err
	}
	in.fileMu.Lock()
	defer in.fileMu.Unlock()
	orig, arch := in.roots(d.Deleted != "")
	if d.Path != "" {
		removeAndPrune(orig, d.Path)
	}
	if d.ArchivePath != "" {
		removeAndPrune(arch, d.ArchivePath)
	}
	os.Remove(in.ThumbPath(id))
	return nil
}

// PurgeTrash deletes documents that have been in the trash longer than
// keep. It returns how many.
func (in *Ingester) PurgeTrash(ctx context.Context, keep time.Duration) (int, error) {
	return in.purge(ctx, time.Now().Add(-keep))
}

// EmptyTrash deletes everything in the trash for good.
func (in *Ingester) EmptyTrash(ctx context.Context) (int, error) {
	return in.purge(ctx, time.Now().Add(time.Hour))
}

func (in *Ingester) purge(ctx context.Context, before time.Time) (int, error) {
	ids, err := in.store.TrashedBefore(ctx, before)
	if err != nil {
		return 0, err
	}
	var errs []error
	n := 0
	for _, id := range ids {
		if err := in.DeleteForever(ctx, id); err != nil {
			errs = append(errs, err)
			continue
		}
		n++
	}
	return n, errors.Join(errs...)
}
