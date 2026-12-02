package ingest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Check compares the database with the files on disk. Database and files
// can't change together atomically, so a crash or power cut at the wrong
// moment can leave them disagreeing. With fix set, Check repairs what it
// safely can:
//
//   - a document whose original was moved but the database not updated is
//     found again by its checksum;
//   - a missing searchable PDF is found next to the original, or the
//     document is read again to make a new one (Reprocess, so Run must be
//     going for that part);
//   - a document whose files were never placed (the import was cut off) is
//     removed from the database, so the file can be added again;
//   - half-written *.tmp copies are removed.
//
// Files that no document points to are reported, never deleted.
type CheckReport struct {
	Documents int      `json:"documents"`
	Fixed     []string `json:"fixed,omitempty"`    // repaired (or, without fix, repairable)
	Problems  []string `json:"problems,omitempty"` // needs a person to look at it
}

func (r *CheckReport) fixed(format string, a ...any) {
	r.Fixed = append(r.Fixed, fmt.Sprintf(format, a...))
}
func (r *CheckReport) problem(format string, a ...any) {
	r.Problems = append(r.Problems, fmt.Sprintf(format, a...))
}

func (in *Ingester) Check(ctx context.Context, fix bool) (*CheckReport, error) {
	in.fileMu.Lock()
	defer in.fileMu.Unlock()
	rep := &CheckReport{}
	docs, err := in.store.FileRefs(ctx)
	if err != nil {
		return nil, err
	}
	rep.Documents = len(docs)

	// A file's place: in the archive or in the trash, and its path there.
	type loc struct {
		trash bool
		rel   string
	}
	usedOrig, usedArch := map[loc]bool{}, map[loc]bool{}
	for _, d := range docs {
		t := d.Deleted != ""
		usedOrig[loc{t, d.Path}], usedArch[loc{t, d.ArchivePath}] = true, true
	}
	label := func(l loc, archive bool) string {
		dir := map[bool]string{false: "originals/", true: "archive/"}[archive]
		if l.trash {
			dir = "trash/" + dir
		}
		return dir + l.rel
	}

	// Files on disk that no document points to.
	looseOrig, looseArch := map[loc]bool{}, map[loc]bool{}
	for _, trash := range []bool{false, true} {
		origRoot, archRoot := in.roots(trash)
		for _, side := range []struct {
			root  string
			used  map[loc]bool
			loose map[loc]bool
		}{{origRoot, usedOrig, looseOrig}, {archRoot, usedArch, looseArch}} {
			err := filepath.WalkDir(side.root, func(p string, e fs.DirEntry, err error) error {
				if err != nil {
					if errors.Is(err, fs.ErrNotExist) {
						return nil // no trash folder yet
					}
					return err
				}
				if e.IsDir() {
					return nil
				}
				rel, _ := filepath.Rel(side.root, p)
				l := loc{trash, rel}
				if side.used[l] {
					return nil
				}
				if strings.HasSuffix(rel, ".tmp") {
					// Left behind by a copy that was cut off; the real file is
					// either complete under its own name or still at the source.
					if fix {
						os.Remove(p)
					}
					rep.fixed("removed the unfinished copy %s", rel)
					return nil
				}
				side.loose[l] = true
				return nil
			})
			if err != nil {
				return nil, err
			}
		}
	}
	sums := map[loc]string{} // loose original -> checksum, computed when needed
	findOriginal := func(checksum string) (loc, bool) {
		for l := range looseOrig {
			sum, ok := sums[l]
			if !ok {
				sum, _ = sha256File(in.FilePath(l.trash, false, l.rel))
				sums[l] = sum
			}
			if sum == checksum {
				return l, true
			}
		}
		return loc{}, false
	}
	exists := func(trash, archive bool, rel string) bool {
		if rel == "" {
			return false
		}
		fi, err := os.Stat(in.FilePath(trash, archive, rel))
		return err == nil && fi.Mode().IsRegular()
	}

	var reread []int64
	for _, d := range docs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := fmt.Sprintf("#%d “%s”", d.ID, d.Title)
		wasTrash := d.Deleted != ""
		trash, path, arch := wasTrash, d.Path, d.ArchivePath
		if !exists(trash, false, path) {
			if found, ok := findOriginal(d.Checksum); ok {
				// Where the original is decides: a crash while moving a
				// document to or from the trash finishes what was started.
				rep.fixed("%s: original found at %s", name, label(found, false))
				delete(looseOrig, found)
				trash, path = found.trash, found.rel
			} else if d.Path == "" {
				// Cut off between storing the document and placing its file.
				// The source is still in the watched folder or the upload
				// queue, so it comes back when the row is gone.
				rep.fixed("%s: its file was never stored, removed so it can be added again", name)
				if fix {
					if _, err := in.store.DeleteDocument(ctx, d.ID); err != nil {
						return nil, err
					}
					os.Remove(in.ThumbPath(d.ID))
				}
				continue
			} else {
				rep.problem("%s: original file missing (%s)", name, label(loc{trash, d.Path}, false))
			}
		}
		if arch != "" && !exists(trash, true, arch) {
			// Archive and original share their name, apart from the extension.
			want := loc{trash, strings.TrimSuffix(path, filepath.Ext(path)) + ".pdf"}
			switch {
			case looseArch[want]:
				rep.fixed("%s: searchable PDF found at %s", name, label(want, true))
				delete(looseArch, want)
				arch = want.rel
			case trash != wasTrash && exists(wasTrash, true, arch):
				// Left behind when the original moved; move it along.
				rel := uniquePath(in.FilePath(trash, true, ""), strings.TrimSuffix(want.rel, ".pdf"), ".pdf", "")
				rep.fixed("%s: searchable PDF moved to %s", name, label(loc{trash, rel}, true))
				if fix {
					if err := moveFile(in.FilePath(wasTrash, true, arch), in.FilePath(trash, true, rel)); err != nil {
						return nil, err
					}
				}
				arch = rel
			case !trash && exists(trash, false, path):
				rep.fixed("%s: searchable PDF missing, reading the document again", name)
				arch = ""
				reread = append(reread, d.ID)
			default:
				rep.problem("%s: searchable PDF missing (%s)", name, label(loc{trash, d.ArchivePath}, true))
			}
		}
		if fix && (trash != wasTrash || path != d.Path || arch != d.ArchivePath) {
			deleted := d.Deleted
			if trash != wasTrash {
				deleted = ""
				if trash {
					deleted = time.Now().UTC().Format(time.RFC3339)
				}
			}
			if err := in.store.SetTrashed(ctx, d.ID, deleted, path, arch); err != nil {
				return nil, err
			}
		}
	}
	for l := range looseOrig {
		rep.problem("%s belongs to no document", label(l, false))
	}
	for l := range looseArch {
		rep.problem("%s belongs to no document", label(l, true))
	}
	if fix {
		for _, id := range reread {
			in.Reprocess(id)
		}
	}
	return rep, nil
}
