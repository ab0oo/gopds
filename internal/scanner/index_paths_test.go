package scanner

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"

	"github.com/ab0oo/gopds/internal/database"
)

func indexFixture(t *testing.T) (*database.DB, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := database.New(filepath.Join(dir, "gopds.db"))
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "books")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	return db, root
}

func writeBook(t *testing.T, root, rel, title, author string) string {
	t.Helper()
	full := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(full)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	// mimetype first, as OCF requires.
	for _, e := range []struct{ name, body string }{
		{"mimetype", "application/epub+zip"},
		{"META-INF/container.xml", `<container><rootfiles><rootfile full-path="content.opf"/></rootfiles></container>`},
		{"content.opf", `<package><metadata xmlns:dc="http://purl.org/dc/elements/1.1/">` +
			`<dc:title>` + title + `</dc:title><dc:creator>` + author + `</dc:creator>` +
			`</metadata><manifest/></package>`},
	} {
		w, err := zw.Create(e.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return full
}

func TestIndexPathsIndexesASingleBook(t *testing.T) {
	db, root := indexFixture(t)
	writeBook(t, root, "Larry Niven/Ringworld/Ringworld.epub", "Ringworld", "Larry Niven")
	sc := New(db)

	out, err := sc.IndexPaths(root, []string{"Larry Niven/Ringworld/Ringworld.epub"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].Action != ActionIndexed {
		t.Fatalf("got %+v, want one %s", out, ActionIndexed)
	}
	books, _ := db.GetAllBooks()
	if len(books) != 1 || books[0].Title != "Ringworld" {
		t.Errorf("library = %+v, want Ringworld indexed", books)
	}
}

// Paths arrive through the importer's mount point, not ours.
func TestIndexPathsResolvesAForeignMountPoint(t *testing.T) {
	db, root := indexFixture(t)
	writeBook(t, root, "Larry Niven/Ringworld/Ringworld.epub", "Ringworld", "Larry Niven")
	sc := New(db)

	// chaptarr would report this as /ebooks/..., gopds sees /app/books/...
	out, err := sc.IndexPaths(root, []string{"/ebooks/Larry Niven/Ringworld/Ringworld.epub"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].Action != ActionIndexed {
		t.Fatalf("got %+v, want the foreign path resolved and indexed", out)
	}
}

func TestIndexPathsRefusesToEscapeTheLibrary(t *testing.T) {
	db, root := indexFixture(t)
	outside := filepath.Join(filepath.Dir(root), "secret.epub")
	writeBook(t, filepath.Dir(root), "secret.epub", "Secret", "Nobody")
	sc := New(db)

	out, err := sc.IndexPaths(root, []string{"../secret.epub", outside}, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range out {
		if o.Action == ActionIndexed {
			t.Errorf("indexed a file outside the library: %+v", o)
		}
	}
	if books, _ := db.GetAllBooks(); len(books) != 0 {
		t.Errorf("library = %+v, want empty", books)
	}
}

// The ordering trap: a rename is a delete of the old path plus an import of the
// new one. The book must keep its id, because review state, locks and download
// links all hang off it.
func TestIndexPathsKeepsTheBookIDAcrossARename(t *testing.T) {
	db, root := indexFixture(t)
	oldRel := "Larry Niven/Ringworld/old-name.epub"
	writeBook(t, root, oldRel, "Ringworld", "Larry Niven")
	sc := New(db)
	if _, err := sc.IndexPaths(root, []string{oldRel}, true); err != nil {
		t.Fatal(err)
	}
	books, _ := db.GetAllBooks()
	if len(books) != 1 {
		t.Fatalf("setup: %d books", len(books))
	}
	originalID := books[0].ID

	// rename on disk
	newRel := "Larry Niven/Ringworld/Larry Niven - Ringworld.epub"
	if err := os.Rename(filepath.Join(root, oldRel), filepath.Join(root, newRel)); err != nil {
		t.Fatal(err)
	}

	// both paths in one request, delete-first order in the slice
	out, err := sc.IndexPaths(root, []string{oldRel, newRel}, true)
	if err != nil {
		t.Fatal(err)
	}
	books, _ = db.GetAllBooks()
	if len(books) != 1 {
		t.Fatalf("after rename: %d books (%+v), want 1\noutcomes: %+v", len(books), books, out)
	}
	if books[0].ID != originalID {
		t.Errorf("book id changed %d -> %d across a rename; review state and locks key off the id",
			originalID, books[0].ID)
	}
	if filepath.Base(books[0].Path) != filepath.Base(newRel) {
		t.Errorf("path = %q, want the new name", books[0].Path)
	}
}

// A file that is genuinely gone should have its row removed.
func TestIndexPathsRemovesAVanishedBook(t *testing.T) {
	db, root := indexFixture(t)
	rel := "Larry Niven/Ringworld/Ringworld.epub"
	full := writeBook(t, root, rel, "Ringworld", "Larry Niven")
	sc := New(db)
	if _, err := sc.IndexPaths(root, []string{rel}, true); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(full); err != nil {
		t.Fatal(err)
	}

	out, err := sc.IndexPaths(root, []string{"/ebooks/" + rel}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].Action != ActionRemoved {
		t.Fatalf("got %+v, want %s", out, ActionRemoved)
	}
	if books, _ := db.GetAllBooks(); len(books) != 0 {
		t.Errorf("library = %+v, want the row removed", books)
	}
}

// A path we cannot resolve must never be taken as "delete the book".
func TestIndexPathsDoesNotRemoveWhenThePathIsSimplyUnknown(t *testing.T) {
	db, root := indexFixture(t)
	rel := "Larry Niven/Ringworld/Ringworld.epub"
	writeBook(t, root, rel, "Ringworld", "Larry Niven")
	sc := New(db)
	if _, err := sc.IndexPaths(root, []string{rel}, true); err != nil {
		t.Fatal(err)
	}

	out, err := sc.IndexPaths(root, []string{"/somewhere/else/Unrelated.epub"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].Action != ActionNotFound {
		t.Fatalf("got %+v, want %s", out, ActionNotFound)
	}
	if books, _ := db.GetAllBooks(); len(books) != 1 {
		t.Errorf("an unresolvable path removed a book: %+v", books)
	}
}

func TestIndexPathsRejectsAnOversizedRequest(t *testing.T) {
	db, root := indexFixture(t)
	sc := New(db)
	paths := make([]string, MaxIndexPaths+1)
	for i := range paths {
		paths[i] = "x.epub"
	}
	if _, err := sc.IndexPaths(root, paths, true); err == nil {
		t.Error("accepted a request above MaxIndexPaths")
	}
}

func TestPathSuffixesLongestFirst(t *testing.T) {
	got := pathSuffixes("/ebooks/A/B/c.epub")
	want := []string{"ebooks/A/B/c.epub", "A/B/c.epub", "B/c.epub", "c.epub"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("suffix %d = %q, want %q", i, got[i], want[i])
		}
	}
}
