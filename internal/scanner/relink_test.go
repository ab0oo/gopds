/* SPDX-License-Identifier: MIT */

package scanner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ab0oo/gopds/internal/database"
)

// scanLibrary indexes root into a fresh-or-existing database.
func scanLibrary(t *testing.T, db *database.DB, root string) {
	t.Helper()
	if err := New(db).Start(root); err != nil {
		t.Fatal(err)
	}
}

func bookIDsByTitle(t *testing.T, db *database.DB) map[string]int {
	t.Helper()
	books, err := db.GetAllBooks()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for _, b := range books {
		out[b.Title] = b.ID
	}
	return out
}

// A book that moves within the library keeps its id.
//
// Renaming an author folder from "James S.A. Corey" to "James S. A. Corey"
// moved 29 books. Every one was indexed as a brand new book while its old row
// sat pointing at a file that no longer existed: 58 rows for 29 books, and 29
// ids retired. The id is the book's identity -- review state, locks and
// download links hang off it -- which is why a rebuild re-reads rows in place
// rather than dropping them.
func TestARenamedAuthorFolderKeepsTheBookIDs(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)
	root := filepath.Join(work, "books")
	db, err := database.New(filepath.Join(work, "gopds.db"))
	if err != nil {
		t.Fatal(err)
	}

	for _, title := range []string{"Leviathan Wakes", "Caliban's War"} {
		dir := filepath.Join(root, "James S.A. Corey", title)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestEPUB(t, filepath.Join(dir, title+".epub"), title)
	}
	scanLibrary(t, db, root)
	before := bookIDsByTitle(t, db)
	if len(before) != 2 {
		t.Fatalf("expected 2 books, got %v", before)
	}

	// Rename the author folder, exactly as happened on disk.
	if err := os.Rename(filepath.Join(root, "James S.A. Corey"), filepath.Join(root, "James S. A. Corey")); err != nil {
		t.Fatal(err)
	}
	scanLibrary(t, db, root)

	after := bookIDsByTitle(t, db)
	books, err := db.GetAllBooks()
	if err != nil {
		t.Fatal(err)
	}
	if len(books) != 2 {
		t.Errorf("got %d rows for 2 books -- the moved files were indexed as new ones", len(books))
		for _, b := range books {
			t.Logf("   #%d %s -> %s", b.ID, b.Title, b.Path)
		}
	}
	for title, id := range before {
		if after[title] != id {
			t.Errorf("%q had id %d and now has %d; the move retired its identity", title, id, after[title])
		}
	}
	for _, b := range books {
		if _, err := os.Stat(b.Path); err != nil {
			t.Errorf("#%d %q still points at a missing file: %s", b.ID, b.Title, b.Path)
		}
	}
}

// Two books whose files are named the same thing must not be relinked onto
// each other. A library has many of those, and a wrong relink puts one book's
// history on another book.
func TestAmbiguousMovesAreNotGuessed(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)
	root := filepath.Join(work, "books")
	db, err := database.New(filepath.Join(work, "gopds.db"))
	if err != nil {
		t.Fatal(err)
	}
	// Same book directory name and same filename under two different authors.
	for _, author := range []string{"Author One", "Author Two"} {
		dir := filepath.Join(root, author, "Collected Stories")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestEPUB(t, filepath.Join(dir, "Collected Stories.epub"), "Collected Stories "+author)
	}
	scanLibrary(t, db, root)
	if books, _ := db.GetAllBooks(); len(books) != 2 {
		t.Fatalf("setup: expected 2 books")
	}

	// Both authors are renamed at once, so both old paths are gone and both
	// new files share the same two-segment tail.
	for _, a := range []string{"Author One", "Author Two"} {
		if err := os.Rename(filepath.Join(root, a), filepath.Join(root, a+" Renamed")); err != nil {
			t.Fatal(err)
		}
	}
	scanLibrary(t, db, root)

	books, err := db.GetAllBooks()
	if err != nil {
		t.Fatal(err)
	}
	// Four rows is the safe outcome: two stale, two new. Two rows would mean
	// a guess was made, and it had a 50% chance of attaching the wrong
	// history to each book.
	live := 0
	for _, b := range books {
		if _, err := os.Stat(b.Path); err == nil {
			live++
		}
	}
	if live != 2 {
		t.Errorf("got %d rows pointing at real files; want 2", live)
	}
	for _, b := range books {
		if b.Title == "Collected Stories Author One" && !containsPath(b.Path, "Author One") {
			t.Errorf("#%d %q was relinked onto the wrong author's file: %s", b.ID, b.Title, b.Path)
		}
		if b.Title == "Collected Stories Author Two" && !containsPath(b.Path, "Author Two") {
			t.Errorf("#%d %q was relinked onto the wrong author's file: %s", b.ID, b.Title, b.Path)
		}
	}
}

// A copy is not a move: if the file is still at the old path, the new one is a
// second copy and deserves its own row.
func TestACopyIsNotTreatedAsAMove(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)
	root := filepath.Join(work, "books")
	db, err := database.New(filepath.Join(work, "gopds.db"))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "An Author", "A Book")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestEPUB(t, filepath.Join(dir, "A Book.epub"), "A Book")
	scanLibrary(t, db, root)
	before := bookIDsByTitle(t, db)

	// Copy it under a second author, leaving the original in place.
	dir2 := filepath.Join(root, "Another Author", "A Book")
	if err := os.MkdirAll(dir2, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestEPUB(t, filepath.Join(dir2, "A Book.epub"), "A Book")
	scanLibrary(t, db, root)

	books, err := db.GetAllBooks()
	if err != nil {
		t.Fatal(err)
	}
	if len(books) != 2 {
		t.Errorf("got %d rows; a copy must get its own row, not steal the original's", len(books))
	}
	if after := bookIDsByTitle(t, db); after["A Book"] != before["A Book"] && len(books) == 1 {
		t.Error("the original row was repointed at the copy")
	}
}

// A bare filename match is not enough on its own.
func TestRelinkNeedsMoreThanAFilename(t *testing.T) {
	if got := tailSegments("book.epub", minRelinkSegments); got != nil {
		t.Errorf("tailSegments on a bare filename = %v; want nothing", got)
	}
	got := tailSegments("Author/Book Dir/book.epub", minRelinkSegments)
	want := []string{"Author/Book Dir/book.epub", "Book Dir/book.epub"}
	if len(got) != len(want) {
		t.Fatalf("got %v; want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("segment %d = %q; want %q (longest first)", i, got[i], want[i])
		}
	}
}

func containsPath(p, seg string) bool {
	return filepath.Base(filepath.Dir(filepath.Dir(p))) == seg ||
		filepath.Base(filepath.Dir(filepath.Dir(p))) == seg+" Renamed"
}
