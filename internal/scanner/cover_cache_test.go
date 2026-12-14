package scanner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ab0oo/gopds/internal/database"
)

// A catalogue copied without its cover cache served 70 of 3,836 books with
// artwork and looked overwhelmingly broken while being entirely intact. These
// cover noticing that, and fixing it without re-reading the whole library.

func coverFixture(t *testing.T) (*database.DB, []int) {
	t.Helper()
	dir := t.TempDir()
	// coverCachePath is relative to the working directory
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	db, err := database.New(filepath.Join(dir, "gopds.db"))
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "books")
	var ids []int
	for i, name := range []string{"A/One/one.epub", "B/Two/two.epub", "C/Three/three.epub"} {
		p := writeBook(t, root, name, "Title", "Author")
		id, err := db.SaveBook(database.Book{Path: p, Title: "T", Author: "A"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, int(id))
		_ = i
	}
	return db, ids
}

func TestInspectCoverCacheCountsWhatIsMissing(t *testing.T) {
	wd, _ := os.Getwd()
	defer os.Chdir(wd)
	db, ids := coverFixture(t)

	state, missing, err := InspectCoverCache(db)
	if err != nil {
		t.Fatal(err)
	}
	if state.Books != 3 || state.Cached != 0 || state.Missing != 3 {
		t.Errorf("state = %+v, want 3 books all missing", state)
	}
	if len(missing) != 3 {
		t.Errorf("missing list has %d, want 3", len(missing))
	}
	if state.Complete() {
		t.Error("Complete() true with every cover missing")
	}

	// cache one, by hand, and the count must follow
	if err := os.MkdirAll("./data/covers", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(coverCachePath(ids[0]), []byte("JPEGDATA"), 0o644); err != nil {
		t.Fatal(err)
	}
	state, _, _ = InspectCoverCache(db)
	if state.Cached != 1 || state.Missing != 2 {
		t.Errorf("state = %+v, want 1 cached / 2 missing", state)
	}
}

// An empty file must not count as cached: that is how a half-written cover
// would otherwise hide a gap forever.
func TestInspectCoverCacheIgnoresEmptyFiles(t *testing.T) {
	wd, _ := os.Getwd()
	defer os.Chdir(wd)
	db, ids := coverFixture(t)
	if err := os.MkdirAll("./data/covers", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(coverCachePath(ids[0]), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	state, _, _ := InspectCoverCache(db)
	if state.Cached != 0 {
		t.Errorf("a zero-byte cover counted as cached: %+v", state)
	}
}

func TestFillMissingCoversLeavesExistingCoversAlone(t *testing.T) {
	wd, _ := os.Getwd()
	defer os.Chdir(wd)
	db, ids := coverFixture(t)
	if err := os.MkdirAll("./data/covers", 0o755); err != nil {
		t.Fatal(err)
	}
	const sentinel = "DO NOT OVERWRITE"
	if err := os.WriteFile(coverCachePath(ids[0]), []byte(sentinel), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := FillMissingCovers(db, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Missing != 2 {
		t.Errorf("considered %d books missing, want 2", res.Missing)
	}
	// the fixtures carry no artwork, so they land in no_artwork rather than
	// filled -- what matters is that the pass did not touch the cached one
	got, err := os.ReadFile(coverCachePath(ids[0]))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != sentinel {
		t.Error("fill overwrote an existing cached cover")
	}
	if res.Filled+res.NoArtwork+res.Failed != 2 {
		t.Errorf("accounted for %d books, want 2: %+v", res.Filled+res.NoArtwork+res.Failed, res)
	}
}

func TestFillMissingCoversDryRunWritesNothing(t *testing.T) {
	wd, _ := os.Getwd()
	defer os.Chdir(wd)
	db, _ := coverFixture(t)
	res, err := FillMissingCovers(db, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	if !res.DryRun || res.Missing != 3 {
		t.Errorf("res = %+v, want a dry run over 3 books", res)
	}
	if _, err := os.Stat("./data/covers"); err == nil {
		if entries, _ := os.ReadDir("./data/covers"); len(entries) > 0 {
			t.Error("a dry run created cover files")
		}
	}
}

func TestFillMissingCoversRespectsLimit(t *testing.T) {
	wd, _ := os.Getwd()
	defer os.Chdir(wd)
	db, _ := coverFixture(t)
	res, err := FillMissingCovers(db, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if n := res.Filled + res.NoArtwork + res.Failed; n != 1 {
		t.Errorf("limit 1 processed %d books: %+v", n, res)
	}
}

// A dry run that cannot predict the outcome is worse than no dry run. The
// first version of this counted every book with no cached cover as one it
// would fill: it promised 12 and delivered 0, because none of those books held
// anything shaped like a cover.
func TestFillDryRunDoesNotPromiseWhatItCannotDeliver(t *testing.T) {
	wd, _ := os.Getwd()
	defer os.Chdir(wd)
	db, _ := coverFixture(t)

	res, err := FillMissingCovers(db, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	// the fixtures carry no images at all, so nothing should be claimed
	if res.WouldAttempt != 0 {
		t.Errorf("dry run would attempt %d books that hold no images at all", res.WouldAttempt)
	}
	if res.NoArtwork != 3 {
		t.Errorf("no_artwork = %d, want 3", res.NoArtwork)
	}
	if res.Filled != 0 {
		t.Errorf("a dry run reported %d filled; it must never claim that", res.Filled)
	}
}

// A corrupt archive is not a book that happens to have no picture in it.
// Reporting one as the other hides a damaged file behind a normal-looking
// outcome -- which is exactly what happened to a book with a CRC failure.
func TestFillSeparatesUnreadableFromNoArtwork(t *testing.T) {
	wd, _ := os.Getwd()
	defer os.Chdir(wd)
	db, _ := coverFixture(t)

	// corrupt one book on disk
	books, err := db.GetAllBooks()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(books[0].Path, []byte("not a zip at all"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := FillMissingCovers(db, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Unreadable != 1 {
		t.Errorf("unreadable = %d, want 1 for the corrupt book", res.Unreadable)
	}
	if res.NoArtwork != 2 {
		t.Errorf("no_artwork = %d, want 2 (the corrupt one must not be counted here)", res.NoArtwork)
	}
	if len(res.Errors) == 0 {
		t.Error("an unreadable book should be named in errors")
	}
}
