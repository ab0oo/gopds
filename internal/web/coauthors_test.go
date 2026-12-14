package web

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"time"

	"github.com/ab0oo/gopds/internal/database"
	"github.com/ab0oo/gopds/internal/scanner"
)

// Both upstreams answer with a list of contributors, and the candidate has to
// carry all of them.
//
// This is the real OpenLibrary payload for "The Last Theorem Arthur C. Clarke",
// trimmed to the fields we read. The lookup kept author_name[0] and dropped
// the rest without a word, so a co-written book came back looking
// single-authored -- and that is what the screen showed, as though it were the
// source's answer.
func TestALookupKeepsEveryAuthorItWasGiven(t *testing.T) {
	const payload = `{"numFound":2,"docs":[
		{"key":"/works/OL8193420W","title":"The Last Theorem",
		 "author_name":["Arthur C. Clarke","Frederik Pohl"],
		 "first_publish_year":2008,"publisher":["Ballantine"],
		 "language":["eng"],"isbn":["9780345470218"],"subject":["Science fiction"]},
		{"key":"/works/OL8193421W","title":"The last theorem",
		 "author_name":["Arthur C. Clarke"],"first_publish_year":2009}
	]}`

	prev := openLibraryBase
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "search.json") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(payload))
			return
		}
		// The work lookup is optional enrichment; 404 keeps the test local.
		http.NotFound(w, r)
	}))
	openLibraryBase = srv.URL
	t.Cleanup(func() { srv.Close(); openLibraryBase = prev })

	s := &Server{}
	results, err := s.searchOpenLibrary(srv.Client(), "The Last Theorem Arthur C. Clarke", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 {
		t.Fatalf("got %d candidates, want 2", len(results))
	}

	first := results[0]
	if first.Author != "Arthur C. Clarke" {
		t.Errorf("author = %q; want the first contributor", first.Author)
	}
	if len(first.Authors) != 2 {
		t.Fatalf("authors = %v; want both contributors -- the second was discarded", first.Authors)
	}
	if first.Authors[0] != "Arthur C. Clarke" || first.Authors[1] != "Frederik Pohl" {
		t.Errorf("authors = %v; want them in the order the source gave", first.Authors)
	}
	// A genuinely single-authored result stays a one-name list.
	if len(results[1].Authors) != 1 {
		t.Errorf("second candidate authors = %v; want exactly one", results[1].Authors)
	}
}

// Merging two sources must not throw the longer contributor list away.
func TestMergingCandidatesKeepsTheRicherAuthorList(t *testing.T) {
	ol := metadataCandidate{Source: "openlibrary:search", Title: "The Last Theorem",
		Author: "Arthur C. Clarke", Authors: []string{"Arthur C. Clarke", "Frederik Pohl"}}
	gb := metadataCandidate{Source: "googlebooks:isbn", Title: "The Last Theorem",
		Author: "Arthur C. Clarke", Authors: []string{"Arthur C. Clarke"},
		Description: "A novel."}

	if got := mergeCandidates(gb, ol); len(got.Authors) != 2 {
		t.Errorf("merging the two-name list into the one-name base gave %v", got.Authors)
	}
	if got := mergeCandidates(ol, gb); len(got.Authors) != 2 {
		t.Errorf("merging a one-name list into the two-name base lost one: %v", got.Authors)
	}
	// And the description still comes across.
	if got := mergeCandidates(ol, gb); got.Description != "A novel." {
		t.Errorf("description = %q; the merge dropped it", got.Description)
	}
}

// The editor sends `authors` as the authoritative list, so the write path has
// to honour it in both directions: adding a co-author and dropping one.
func TestWritingTheAuthorList(t *testing.T) {
	t.Run("adds a co-author to a single-authored book", func(t *testing.T) {
		db, id, epub := agentFixture(t, `<dc:title>The Last Theorem</dc:title>`+
			`<dc:creator opf:role="aut">Arthur C. Clarke</dc:creator>`+
			`<dc:identifier id="uuid_id">abc</dc:identifier>`)
		s := &Server{db: db}
		rec := call(t, s.HandleUpdateMetadata, http.MethodPut,
			`{"authors":["Arthur C. Clarke","Frederik Pohl"]}`, id)
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		live, err := scanner.ExtractLiveMetadata(epub)
		if err != nil {
			t.Fatal(err)
		}
		if len(live.Authors) != 2 || live.Authors[1] != "Frederik Pohl" {
			t.Fatalf("authors = %v; want both", live.Authors)
		}
		// The author that was already there keeps its attributes.
		if opf := readOPF(t, epub); !strings.Contains(opf, `opf:role="aut"`) {
			t.Errorf("the existing creator lost opf:role:\n%s", opf)
		}
	})

	t.Run("drops a co-author when the list says so", func(t *testing.T) {
		db, id, epub := agentFixture(t, `<dc:title>Flare</dc:title>`+
			`<dc:creator>Roger Zelazny</dc:creator>`+
			`<dc:creator>Tomas T. Thomas</dc:creator>`+
			`<dc:identifier id="uuid_id">abc</dc:identifier>`)
		s := &Server{db: db}
		rec := call(t, s.HandleUpdateMetadata, http.MethodPut,
			`{"authors":["Roger Zelazny"]}`, id)
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		live, err := scanner.ExtractLiveMetadata(epub)
		if err != nil {
			t.Fatal(err)
		}
		if len(live.Authors) != 1 || live.Authors[0] != "Roger Zelazny" {
			t.Fatalf("authors = %v; want just the one the caller kept", live.Authors)
		}
	})

	t.Run("a list that mentions nobody is refused, not obeyed", func(t *testing.T) {
		db, id, epub := agentFixture(t, `<dc:title>Flare</dc:title>`+
			`<dc:creator>Roger Zelazny</dc:creator>`+
			`<dc:creator>Tomas T. Thomas</dc:creator>`+
			`<dc:identifier id="uuid_id">abc</dc:identifier>`)
		s := &Server{db: db}
		// An empty list would leave the book claiming no author at all. The
		// writer declines to do it, so the request has to be refused rather
		// than answered with a 200 and no change.
		rec := call(t, s.HandleUpdateMetadata, http.MethodPut, `{"authors":[]}`, id)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("status %d: an empty author list should be refused, not silently ignored", rec.Code)
		}
		live, err := scanner.ExtractLiveMetadata(epub)
		if err != nil {
			t.Fatal(err)
		}
		if len(live.Authors) != 2 {
			t.Errorf("authors = %v; the refused write changed the file", live.Authors)
		}
	})
}

// Editing the identifier of a book that declares several has to change the one
// the editor showed, and leave the uuid that <package unique-identifier>
// points at alone.
//
// This shape is from a real book: the uuid is first and carries the package's
// unique-identifier, while extraction prefers the ISBN seven elements later.
// Writing the primary value into the first element destroyed the uuid, and the
// write guard refused the result -- which made 11 of every 100 books in a real
// library unsaveable, correctly but uselessly.
func TestEditingTheIdentifierOfAMultiIdentifierBook(t *testing.T) {
	const many = `<dc:title>Destination Unknown</dc:title>` +
		`<dc:creator>Agatha Christie</dc:creator>` +
		`<dc:identifier id="uuid_id" opf:scheme="UUID">urn:uuid:6026f9b7</dc:identifier>` +
		`<dc:identifier opf:scheme="calibre">d0bd1114</dc:identifier>` +
		`<dc:identifier opf:scheme="AMAZON">B001KSQJX8</dc:identifier>` +
		`<dc:identifier opf:scheme="ISBN">9780007154906</dc:identifier>`

	t.Run("a read-modify-write is a no-op, not a refusal", func(t *testing.T) {
		db, id, epub := agentFixture(t, many)
		s := &Server{db: db}
		before, err := scanner.ExtractLiveMetadata(epub)
		if err != nil {
			t.Fatal(err)
		}
		if before.Identifier != "9780007154906" {
			t.Fatalf("fixture assumption wrong: primary identifier is %q", before.Identifier)
		}
		rec := call(t, s.HandleUpdateMetadata, http.MethodPut,
			`{"title":"Destination Unknown","identifier":"9780007154906","series":"Poirot"}`, id)
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		after, err := scanner.ExtractLiveMetadata(epub)
		if err != nil {
			t.Fatal(err)
		}
		if len(after.Identifiers) != 4 {
			t.Errorf("identifiers = %v; want all four kept", after.Identifiers)
		}
		if opf := readOPF(t, epub); !strings.Contains(opf, "urn:uuid:6026f9b7") {
			t.Errorf("the uuid the package unique-identifier points at was destroyed:\n%s", opf)
		}
	})

	t.Run("a real edit lands on the element that held the old value", func(t *testing.T) {
		db, id, epub := agentFixture(t, many)
		s := &Server{db: db}
		rec := call(t, s.HandleUpdateMetadata, http.MethodPut,
			`{"identifier":"9780062073488"}`, id)
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		opf := readOPF(t, epub)
		if !strings.Contains(opf, `opf:scheme="ISBN">9780062073488<`) {
			t.Errorf("the new ISBN did not land on the ISBN element:\n%s", opf)
		}
		if !strings.Contains(opf, `opf:scheme="UUID">urn:uuid:6026f9b7<`) {
			t.Errorf("the uuid was overwritten:\n%s", opf)
		}
		if strings.Contains(opf, "9780007154906") {
			t.Error("the old ISBN is still in the file; the edit was added rather than applied")
		}
		after, err := scanner.ExtractLiveMetadata(epub)
		if err != nil {
			t.Fatal(err)
		}
		if len(after.Identifiers) != 4 {
			t.Errorf("identifiers = %v; want four still", after.Identifiers)
		}
	})
}

// A book declaring the same subject twice must still be editable.
//
// Extraction dedupes subjects, so a file with seven dc:subject elements and
// one repeated value came back with six. Handing that list to the writer
// pruned the seventh element, the guard refused the undeclared loss, and the
// book could not be saved at all. Three books in a 3,825-book library are in
// this state; the sweep found them and the synthetic corpus did not.
func TestABookWithADuplicateSubjectIsStillEditable(t *testing.T) {
	const dupes = `<dc:title>The Best of Isaac Asimov</dc:title>` +
		`<dc:creator>Isaac Asimov</dc:creator>` +
		`<dc:identifier id="uuid_id">abc</dc:identifier>` +
		`<dc:subject>Science fiction</dc:subject>` +
		`<dc:subject>General</dc:subject>` +
		`<dc:subject>Fiction</dc:subject>` +
		`<dc:subject>Short stories</dc:subject>` +
		`<dc:subject>Science fiction</dc:subject>` +
		`<dc:subject>American</dc:subject>`

	db, id, epub := agentFixture(t, dupes)
	s := &Server{db: db}

	live, err := scanner.ExtractLiveMetadata(epub)
	if err != nil {
		t.Fatal(err)
	}
	if len(live.Subjects) != 5 {
		t.Logf("extraction returns %d subjects for 6 elements: %v", len(live.Subjects), live.Subjects)
	}

	// The editor's save: every single-valued field read back, subjects
	// untouched and therefore absent from the body.
	rec := call(t, s.HandleUpdateMetadata, http.MethodPut,
		`{"title":"The Best of Isaac Asimov","author":"Isaac Asimov","series":"Collections"}`, id)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s -- a book with a duplicate subject must still be saveable", rec.Code, rec.Body.String())
	}
	if opf := readOPF(t, epub); strings.Count(opf, "<dc:subject") != 6 {
		t.Errorf("dc:subject element count changed; the save pruned a subject:\n%s", opf)
	}
	after, err := scanner.ExtractLiveMetadata(epub)
	if err != nil {
		t.Fatal(err)
	}
	if after.Series != "Collections" {
		t.Errorf("series = %q; the field that WAS sent did not get written", after.Series)
	}

	// And a deliberate subject edit still works, duplicate and all.
	rec = call(t, s.HandleUpdateMetadata, http.MethodPatch,
		`{"subjects":["Science fiction","Short stories"]}`, id)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	after, err = scanner.ExtractLiveMetadata(epub)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Subjects) != 2 {
		t.Errorf("subjects = %v; want exactly the two asked for", after.Subjects)
	}
}

// A dry run must describe the future, not claim the past.
//
// The enrich apply reported `"description": "applied"` and `written: [...]` on
// a dry run that wrote nothing. The cover filler told the same lie and was
// fixed; this one survived. A report that cannot be told apart from a real one
// is worse than no report.
func TestAnEnrichDryRunDoesNotClaimItWrote(t *testing.T) {
	db, id, epub := agentFixture(t, `<dc:title>Artemis</dc:title>`+
		`<dc:creator>Andy Weir</dc:creator>`+
		`<dc:identifier id="uuid_id">abc</dc:identifier>`)
	if err := db.SaveProposals([]database.Proposal{{
		BookID: id, Field: "description", New: "A heist on the moon.",
		Source: "googlebooks", Confidence: "high",
	}}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	s := &Server{db: db}

	before, err := os.ReadFile(epub)
	if err != nil {
		t.Fatal(err)
	}

	rec := call(t, s.HandleEnrichApply, http.MethodPost,
		`{"apply":[{"book_id":`+strconv.Itoa(id)+`,"field":"description"}],"dry_run":true}`, id)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, `"applied"`) {
		t.Errorf("a dry run reported \"applied\":\n%s", body)
	}
	if !strings.Contains(body, "would") {
		t.Errorf("a dry run should say what it would do:\n%s", body)
	}
	after, err := os.ReadFile(epub)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("the dry run changed the file")
	}
}

// A write attempted during a library scan must not half-apply.
//
// Observed on a forced rescan of a real library: SQLite has one writer, a scan
// holds it for minutes, and the metadata write path rewrites the EPUB first
// and updates the cache second. Nineteen consecutive requests returned
// "Failed to update EPUB metadata" while the file advanced from Contention 1
// to Contention 20 and the database stayed at Contention 1 -- the caller told
// it failed, the file saying otherwise, and the catalogue serving the stale
// value with no sign anything was wrong.
func TestAWriteDuringAScanIsRefusedBeforeTheFileIsTouched(t *testing.T) {
	db, id, epub := agentFixture(t, `<dc:title>A Deadly Affair</dc:title>`+
		`<dc:creator>Agatha Christie</dc:creator>`+
		`<dc:identifier id="uuid_id">abc</dc:identifier>`+
		`<dc:description>A collection.</dc:description>`)
	s := &Server{db: db}

	before, err := os.ReadFile(epub)
	if err != nil {
		t.Fatal(err)
	}

	s.rebuildMu.Lock()
	s.rebuildState.Running = true
	s.rebuildMu.Unlock()

	for _, c := range []struct {
		name string
		h    http.HandlerFunc
		verb string
	}{
		{"PUT", s.HandleUpdateMetadata, http.MethodPut},
		{"PATCH", s.HandlePatchMetadata, http.MethodPatch},
	} {
		rec := call(t, c.h, c.verb, `{"series":"Contention"}`, id)
		if rec.Code != http.StatusConflict {
			t.Errorf("%s during a scan -> %d; want 409 so the write is never started: %s",
				c.name, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "scan is running") {
			t.Errorf("%s refusal does not say why: %s", c.name, rec.Body.String())
		}
		if rec.Header().Get("Retry-After") == "" {
			t.Errorf("%s refusal carries no Retry-After", c.name)
		}
	}

	after, err := os.ReadFile(epub)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("the EPUB was modified by a write that was refused")
	}

	// And once the scan is done, the same write goes through.
	s.rebuildMu.Lock()
	s.rebuildState.Running = false
	s.rebuildMu.Unlock()
	rec := call(t, s.HandlePatchMetadata, http.MethodPatch, `{"series":"Contention"}`, id)
	if rec.Code != http.StatusOK {
		t.Fatalf("after the scan: %d %s", rec.Code, rec.Body.String())
	}
	live, err := scanner.ExtractLiveMetadata(epub)
	if err != nil {
		t.Fatal(err)
	}
	if live.Series != "Contention" {
		t.Errorf("series = %q; the write after the scan did not land", live.Series)
	}
	if live.Description != "A collection." {
		t.Errorf("description = %q; the refused writes damaged the file", live.Description)
	}
}

// And if the cache update fails anyway -- the scan starting a microsecond
// after the check -- the report says what is true: the file changed.
func TestAStaleCacheIsReportedAsSuchAndNotAsAFailure(t *testing.T) {
	err := cacheStaleError{errors.New("update metadata cache: database is locked (5) (SQLITE_BUSY)")}
	msg := err.Error()
	for _, want := range []string{"EPUB was written", "catalogue is stale", "rescan?force=true"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the message omits %q, so a caller cannot tell a half-applied write from a failed one:\n%s", want, msg)
		}
	}
	if strings.Contains(strings.ToLower(msg), "failed to update epub") {
		t.Error("the message claims the EPUB was not updated, which is the lie being fixed")
	}
}

// Editing the identifier of a book whose elements repeat a value must work.
//
// This is the exact shape of Zodiac Academy 8 in a real library: three
// dc:identifier elements, two of which hold the same uuid. Extraction dedupes
// to two values, so rebuilding the list from them and handing it to the writer
// pruned the third element and the guard refused the write -- correctly, but
// it meant the edit was impossible. 640 books, 16.7% of that library, are in
// this state.
func TestEditingTheIdentifierWhenTwoElementsShareAValue(t *testing.T) {
	const shape = `<dc:title>Zodiac Academy 8: Sorrow and Starlight</dc:title>` +
		`<dc:creator>Caroline Peckham</dc:creator>` +
		`<dc:identifier opf:scheme="MOBI-ASIN">B09NGPJ36S</dc:identifier>` +
		`<dc:identifier id="uuid_id" opf:scheme="uuid">urn:uuid:bb67cc3a</dc:identifier>` +
		`<dc:identifier opf:scheme="calibre">urn:uuid:bb67cc3a</dc:identifier>`

	db, id, epub := agentFixture(t, shape)
	s := &Server{db: db}

	live, err := scanner.ExtractLiveMetadata(epub)
	if err != nil {
		t.Fatal(err)
	}
	if live.Identifier != "B09NGPJ36S" || len(live.Identifiers) != 2 {
		t.Fatalf("fixture assumption wrong: primary=%q identifiers=%v", live.Identifier, live.Identifiers)
	}

	rec := call(t, s.HandleUpdateMetadata, http.MethodPut, `{"identifier":"9781685631123"}`, id)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s -- the edit must be possible on this shape", rec.Code, rec.Body.String())
	}

	opf := readOPF(t, epub)
	if strings.Count(opf, "<dc:identifier") != 3 {
		t.Errorf("identifier element count changed:\n%s", opf)
	}
	if !strings.Contains(opf, `opf:scheme="MOBI-ASIN">9781685631123<`) {
		t.Errorf("the new value did not land on the element that held the old one:\n%s", opf)
	}
	for _, keep := range []string{`id="uuid_id" opf:scheme="uuid">urn:uuid:bb67cc3a<`, `opf:scheme="calibre">urn:uuid:bb67cc3a<`} {
		if !strings.Contains(opf, keep) {
			t.Errorf("lost %s:\n%s", keep, opf)
		}
	}

	// And asking for a value the book already carries elsewhere is refused
	// with the reason, not with a generic failure.
	rec = call(t, s.HandleUpdateMetadata, http.MethodPut, `{"identifier":"urn:uuid:bb67cc3a"}`, id)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status %d; want 400 naming the conflict: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "already on this book") {
		t.Errorf("refusal does not say why: %s", rec.Body.String())
	}
}
