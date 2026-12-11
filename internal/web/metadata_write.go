// SPDX-License-Identifier: MIT

package web

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/ab0oo/gopds/internal/database"
	"github.com/ab0oo/gopds/internal/scanner"
)

// fieldChange is a before/after pair for one metadata field.
type fieldChange struct {
	From any `json:"from"`
	To   any `json:"to"`
}

// writeReport tells the caller exactly what a write did, so verifying an edit
// is reading a response rather than re-parsing the file afterwards.
type writeReport struct {
	BookID  int                    `json:"book_id"`
	DryRun  bool                   `json:"dry_run"`
	Changed map[string]fieldChange `json:"changed"`
	Bytes   *fieldChange           `json:"bytes,omitempty"`
	Applied []string               `json:"applied_fields"`
	Skipped []string               `json:"unchanged_fields"`
}

func newWriteReport(bookID int, dryRun bool) *writeReport {
	return &writeReport{
		BookID:  bookID,
		DryRun:  dryRun,
		Changed: map[string]fieldChange{},
		Applied: []string{},
		Skipped: []string{},
	}
}

func (r *writeReport) note(field string, from, to any) {
	if fmt.Sprint(from) == fmt.Sprint(to) {
		r.Skipped = append(r.Skipped, field)
		return
	}
	r.Changed[field] = fieldChange{From: from, To: to}
	r.Applied = append(r.Applied, field)
}

// metadataFields is the set a caller may address, used for validation and for
// the capabilities document.
var metadataFields = []string{
	"title", "author", "authors", "language", "identifier", "identifiers",
	"publisher", "date", "description", "subjects", "series", "series_index",
}

// liveMetadataOf reads what the EPUB currently says, tolerating a file whose
// metadata cannot be parsed.
func liveMetadataOf(path string) *scanner.EPUBMetadata {
	live, err := scanner.ExtractLiveMetadata(path)
	if err != nil || live == nil {
		return &scanner.EPUBMetadata{}
	}
	return live
}

// metadataIntent is a resolved write: the full target state plus the report of
// how it differs from the file on disk.
type metadataIntent struct {
	update scanner.MetadataUpdate
	report *writeReport
}

// resolveMetadataIntent diffs a desired end state against the live file.
//
// Both verbs build the end state the same way -- the fields the request sent,
// merged over what the file already holds. This records the diff and refuses a
// write that would blank the title, the one field an EPUB cannot do without.
func resolveMetadataIntent(bookID int, live *scanner.EPUBMetadata, want scanner.MetadataUpdate, dryRun bool) (*metadataIntent, error) {
	if strings.TrimSpace(want.Title) == "" {
		return nil, fmt.Errorf("title cannot be empty")
	}
	// An explicitly empty author list would leave the book claiming no author
	// at all. The writer ignores it, which means a caller asking for that gets
	// a 200 and no change -- so say no instead of pretending.
	if n, declared := want.DeclaredCount("creator"); declared && n == 0 {
		return nil, fmt.Errorf("author list cannot be empty: send the authors to keep, or omit the field to leave it alone")
	}
	if strings.TrimSpace(want.Creator) == "" && len(want.Creators) == 0 {
		want.Creator = "Unknown Author"
	}

	rep := newWriteReport(bookID, dryRun)
	rep.note("title", live.Title, want.Title)
	if len(want.Creators) > 0 {
		rep.note("authors", live.Authors, want.Creators)
	} else {
		rep.note("author", live.Author, want.Creator)
	}
	rep.note("language", live.Language, want.Language)
	if len(want.Identifiers) > 0 {
		rep.note("identifiers", live.Identifiers, want.Identifiers)
	} else {
		rep.note("identifier", live.Identifier, want.Identifier)
	}
	rep.note("publisher", live.Publisher, want.Publisher)
	rep.note("date", live.Date, want.Date)
	rep.note("description", live.Description, want.Description)
	rep.note("subjects", live.Subjects, want.Subjects)
	rep.note("series", live.Series, want.Series)
	rep.note("series_index", live.SeriesIndex, want.SeriesIndex)

	return &metadataIntent{update: want, report: rep}, nil
}

// commitMetadata writes the resolved intent to the EPUB and refreshes the
// cache rows that derive from it. A dry run returns the report untouched.
// errScanRunning means a library scan holds the writer that a metadata write
// needs for its cache update.
//
// A scan of a real library runs for minutes and SQLite has one writer, so a
// write attempted during one gets SQLITE_BUSY on the cache update -- AFTER the
// EPUB has already been rewritten. That was observed on a forced rescan: 19
// consecutive requests returned "Failed to update EPUB metadata" while the
// file advanced from Contention 1 to Contention 20 and the database stayed at
// Contention 1. The caller was told it failed, the file says otherwise, and
// the catalogue served the stale value with no sign anything was wrong.
//
// So a write that cannot finish is not started.
var errScanRunning = errors.New("a library scan is running and holds the metadata cache; the EPUB was not touched")

// cacheStaleError is the honest report of a half-applied write: the file
// changed, the cache did not. It cannot be reported as a plain failure,
// because the file is not what it was.
type cacheStaleError struct{ err error }

func (e cacheStaleError) Error() string {
	return "the EPUB was written but the metadata cache was not updated (" + e.err.Error() +
		"); the file is correct and the catalogue is stale -- run POST /api/admin/rescan?force=true to reconcile"
}

func (e cacheStaleError) Unwrap() error { return e.err }

// scanRunning reports whether a scan or rebuild currently holds the writer.
func (s *Server) scanRunning() bool {
	s.rebuildMu.Lock()
	defer s.rebuildMu.Unlock()
	return s.rebuildState.Running
}

func (s *Server) commitMetadata(book *database.Book, bookPath string, intent *metadataIntent) (*scanner.EPUBMetadata, error) {
	if intent.report.DryRun {
		return nil, nil
	}

	// Checked before the file is touched, not after: the cache update cannot
	// be rolled back out of a rewritten EPUB.
	if s.scanRunning() {
		return nil, errScanRunning
	}

	before, _ := os.Stat(bookPath)

	meta, err := scanner.UpdateEPUBMetadata(bookPath, intent.update)
	if err != nil {
		return nil, err
	}

	after, statErr := os.Stat(bookPath)
	if statErr != nil {
		return nil, statErr
	}
	if before != nil {
		intent.report.Bytes = &fieldChange{From: before.Size(), To: after.Size()}
	}

	title := intent.update.Title
	author := intent.update.Creator
	if len(intent.update.Creators) > 0 {
		author = intent.update.Creators[0]
	}
	description := intent.update.Description
	subjects := intent.update.Subjects
	series := intent.update.Series
	seriesIndex := intent.update.SeriesIndex
	if meta != nil {
		if strings.TrimSpace(meta.Title) != "" {
			title = strings.TrimSpace(meta.Title)
		}
		if strings.TrimSpace(meta.Author) != "" {
			author = strings.TrimSpace(meta.Author)
		}
		description = strings.TrimSpace(meta.Description)
		subjects = meta.Subjects
		series = strings.TrimSpace(meta.Series)
		seriesIndex = strings.TrimSpace(meta.SeriesIndex)
	}

	modTime := after.ModTime()
	if err := s.db.UpdateBookMetadata(book.ID, title, author, description, modTime); err != nil {
		return meta, cacheStaleError{fmt.Errorf("update metadata cache: %w", err)}
	}
	if err := s.db.UpdateBookSeries(book.ID, series, seriesIndex, modTime); err != nil {
		return meta, cacheStaleError{fmt.Errorf("update series cache: %w", err)}
	}
	category, subcategory := scanner.BookCategories(libraryRootPath(), bookPath, subjects)
	if err := s.db.UpdateBookCategory(book.ID, category, subcategory, modTime); err != nil {
		return meta, cacheStaleError{fmt.Errorf("update category cache: %w", err)}
	}
	if category != book.Category || subcategory != book.Subcategory {
		intent.report.Changed["category"] = fieldChange{
			From: strings.TrimSpace(book.Category + "/" + book.Subcategory),
			To:   strings.TrimSpace(category + "/" + subcategory),
		}
	}
	return meta, nil
}

func libraryRootPath() string {
	root := strings.TrimSpace(os.Getenv("BOOK_PATH"))
	if root == "" {
		root = "./books"
	}
	return root
}
