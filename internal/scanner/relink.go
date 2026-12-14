/* SPDX-License-Identifier: MIT */

package scanner

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"

	"github.com/ab0oo/gopds/internal/database"
)

// Recognising a book that moved on disk.
//
// A book's id is its identity: review state, locks and download links all hang
// off it, which is why a rebuild re-reads rows in place instead of dropping
// them. So a file that moves must keep its row.
//
// RelinkMovedBookTx already handled one kind of move -- the whole library
// mounted somewhere else -- by matching the library-relative path exactly. It
// cannot see a move WITHIN the library, because that changes the relative path
// it keys on. Renaming an author folder from "James S.A. Corey" to
// "James S. A. Corey" moved 29 books, and every one was indexed as a brand new
// book while its old row sat pointing at a file that was gone: 58 rows for 29
// books, and 29 ids quietly retired.
//
// This closes that, conservatively. A relink happens only when
//
//   - the trailing path components match, at least the book's own directory
//     and filename, so a bare filename collision is not enough;
//   - exactly one row matches at the longest matching length, so an ambiguous
//     match is left alone rather than guessed at;
//   - the file at the candidate's old path is really gone -- a file still
//     sitting there is a second copy, not a move.
//
// Failing any of those, the book is indexed as new, which is the behaviour
// this replaces and is never worse than it.

// minRelinkSegments is how much of the tail has to agree. Two segments means
// the containing directory and the filename: "Abaddon's Gate/book.epub". One
// would mean a filename alone, and a library has many books whose files are
// named the same thing.
const minRelinkSegments = 2

// movedBookIndex answers "is this new file a book I already know?" from a
// single read of the books table.
type movedBookIndex struct {
	// bySuffix maps a trailing run of path segments to the rows whose relative
	// path ends with it.
	bySuffix map[string][]database.BookPathIndex
	byPath   map[string]struct{}
}

func newMovedBookIndex(rows []database.BookPathIndex) *movedBookIndex {
	idx := &movedBookIndex{
		bySuffix: make(map[string][]database.BookPathIndex, len(rows)*2),
		byPath:   make(map[string]struct{}, len(rows)),
	}
	for _, r := range rows {
		idx.byPath[r.Path] = struct{}{}
		if r.RelPath == "" {
			continue
		}
		for _, suf := range tailSegments(r.RelPath, minRelinkSegments) {
			idx.bySuffix[suf] = append(idx.bySuffix[suf], r)
		}
	}
	return idx
}

// tailSegments returns the trailing runs of a path with at least min segments,
// longest first.
func tailSegments(p string, min int) []string {
	parts := []string{}
	for _, seg := range strings.Split(filepath.ToSlash(p), "/") {
		if seg != "" && seg != "." {
			parts = append(parts, seg)
		}
	}
	if len(parts) < min {
		return nil
	}
	out := make([]string, 0, len(parts)-min+1)
	for i := 0; i+min <= len(parts); i++ {
		out = append(out, strings.Join(parts[i:], "/"))
	}
	return out
}

// findMoved returns the id of the book this path used to be recorded under, or
// 0 when there is no unambiguous answer.
func (idx *movedBookIndex) findMoved(relPath, newPath string) (int, string) {
	if idx == nil || relPath == "" {
		return 0, ""
	}
	// A row already recorded at this exact path is not a move.
	if _, taken := idx.byPath[newPath]; taken {
		return 0, ""
	}
	for _, suf := range tailSegments(relPath, minRelinkSegments) {
		gone := []database.BookPathIndex{}
		for _, cand := range idx.bySuffix[suf] {
			if cand.Path == newPath {
				continue
			}
			// Still on disk: a separate copy, not the same book moved.
			if _, err := os.Stat(cand.Path); err == nil {
				continue
			}
			gone = append(gone, cand)
		}
		switch len(gone) {
		case 0:
			continue // try a shorter tail
		case 1:
			return gone[0].ID, gone[0].Path
		default:
			// Several books whose files are all missing share this tail. Any
			// choice would be a guess, and a wrong relink puts one book's
			// history on another book.
			return 0, ""
		}
	}
	return 0, ""
}

// forget drops a row from the index once it has been relinked, so a second
// file cannot claim the same row.
func (idx *movedBookIndex) forget(id int, newPath string) {
	if idx == nil {
		return
	}
	idx.byPath[newPath] = struct{}{}
	for suf, rows := range idx.bySuffix {
		kept := rows[:0]
		for _, r := range rows {
			if r.ID != id {
				kept = append(kept, r)
			}
		}
		idx.bySuffix[suf] = kept
	}
}

// relinkMovedWithinLibrary repoints a known book at a path it has moved to.
func (s *Scanner) relinkMovedWithinLibrary(tx *sql.Tx, idx *movedBookIndex, relPath, newPath string) (bool, error) {
	id, oldPath := idx.findMoved(relPath, newPath)
	if id == 0 {
		return false, nil
	}
	if err := s.db.RelinkRenamedBookTx(tx, id, newPath, relPath); err != nil {
		return false, err
	}
	idx.forget(id, newPath)
	_ = oldPath
	return true, nil
}
