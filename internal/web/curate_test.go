// SPDX-License-Identifier: MIT

package web

import (
	"archive/zip"
	"bytes"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ab0oo/gopds/internal/database"
	"github.com/ab0oo/gopds/internal/normalize"
	"github.com/ab0oo/gopds/internal/scanner"
)

// curateFixture builds a one-book library whose EPUB is valid enough for both
// metadata and cover writes, and runs the test from inside it so the
// ./data/covers cache lands in a temp dir.
func curateFixture(t *testing.T, metadataInner string) (*database.DB, int, string) {
	t.Helper()
	return curateFixtureWith(t, metadataInner, "", nil)
}

// curateFixtureWith adds manifest items and archive entries, for books that
// need a real cover.
func curateFixtureWith(t *testing.T, metadataInner, manifestExtra string, extra map[string][]byte) (*database.DB, int, string) {
	t.Helper()
	t.Setenv("CATEGORY_SOURCE", "subject")
	dir := t.TempDir()
	t.Setenv("BOOK_PATH", dir)
	t.Chdir(dir)

	db, err := database.New(filepath.Join(dir, "gopds.db"))
	if err != nil {
		t.Fatal(err)
	}

	bookDir := filepath.Join(dir, "Larry Niven", "Dream Park")
	if err := os.MkdirAll(bookDir, 0o755); err != nil {
		t.Fatal(err)
	}
	epub := filepath.Join(bookDir, "Dream Park.epub")
	f, err := os.Create(epub)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, body := range extra {
		w, _ := zw.Create(name)
		_, _ = w.Write(body)
	}
	for name, body := range map[string]string{
		"mimetype": "application/epub+zip",
		"META-INF/container.xml": `<?xml version="1.0"?><container xmlns="urn:oasis:names:tc:opendocument:xmlns:container" version="1.0">` +
			`<rootfiles><rootfile full-path="content.opf" media-type="application/oebps-package+xml"/></rootfiles></container>`,
		"content.opf": `<?xml version="1.0"?>
<package xmlns="http://www.idpf.org/2007/opf" version="2.0" unique-identifier="u">
<metadata xmlns:dc="http://purl.org/dc/elements/1.1/">` + metadataInner + `</metadata>
<manifest><item id="t" href="t.xhtml" media-type="application/xhtml+xml"/>` + manifestExtra + `</manifest>
<spine><itemref idref="t"/></spine>
</package>`,
		"t.xhtml": `<html><body><p>text</p></body></html>`,
	} {
		w, _ := zw.Create(name)
		_, _ = w.Write([]byte(body))
	}
	_ = zw.Close()
	_ = f.Close()

	id, err := db.SaveBook(database.Book{Path: epub, Title: "Dream Park", Author: "Larry Niven", ModTime: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	return db, int(id), epub
}

const dreamParkEN = `<dc:title>Dream Park</dc:title><dc:creator>Larry Niven</dc:creator>` +
	`<dc:identifier id="u">uuid-1</dc:identifier><dc:language>en</dc:language>`

func dreamParkMatch(lang, isbn string) *metadataCandidate {
	return &metadataCandidate{
		Source: "openlibrary", Title: "Dream Park", Author: "Larry Niven",
		Language: lang, Identifier: isbn,
		Description: "A murder in a theme park.",
		Subjects:    []string{"Fiction", "Science Fiction"},
	}
}

// stubLookup answers every lookup with one candidate, and counts the calls.
func stubLookup(c *metadataCandidate, conf normalize.Confidence, err error, calls *int) *curateHooks {
	return &curateHooks{
		lookup: func(*http.Client, normalize.MatchInput, string) (*metadataCandidate, normalize.Confidence, error) {
			*calls++
			return c, conf, err
		},
		covers: func(*http.Client, string) []coverCandidate { return nil },
	}
}

func liveOf(t *testing.T, path string) *scanner.EPUBMetadata {
	t.Helper()
	m, err := scanner.ExtractLiveMetadata(path)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestCurateWritesAnExactMatchIntoTheEPUB(t *testing.T) {
	db, id, epub := curateFixture(t, dreamParkEN)
	calls := 0
	s := &Server{db: db, curate: stubLookup(dreamParkMatch("eng", ""), normalize.ConfidenceExact, nil, &calls)}

	res := s.curateBook(nil, id)
	if res.Skipped != "" || res.Err != "" {
		t.Fatalf("unexpected result: %s", res.summary())
	}
	if !contains(res.Wrote, "description") || !contains(res.Wrote, "subjects") {
		t.Fatalf("wrote %v, want description and subjects", res.Wrote)
	}
	live := liveOf(t, epub)
	if live.Description != "A murder in a theme park." {
		t.Errorf("EPUB description = %q", live.Description)
	}
	if len(live.Subjects) != 2 {
		t.Errorf("EPUB subjects = %v", live.Subjects)
	}
	// The cached row follows the file, and the book is stamped as looked up.
	book, _ := db.GetBookByID(strconv.Itoa(id))
	if book.Description != "A murder in a theme park." {
		t.Errorf("cached description = %q", book.Description)
	}
	enr, _ := db.GetEnrichment(id)
	if enr == nil || enr.AttemptedAt.IsZero() {
		t.Error("book not stamped as attempted")
	}
}

func TestCurateNeverOverwritesALocalValue(t *testing.T) {
	db, id, epub := curateFixture(t, dreamParkEN+`<dc:description>Local blurb.</dc:description>`)
	calls := 0
	s := &Server{db: db, curate: stubLookup(dreamParkMatch("eng", ""), normalize.ConfidenceExact, nil, &calls)}

	res := s.curateBook(nil, id)
	if contains(res.Wrote, "description") {
		t.Errorf("description overwritten: %s", res.summary())
	}
	if got := liveOf(t, epub).Description; got != "Local blurb." {
		t.Errorf("EPUB description = %q, want the local value kept", got)
	}
}

func TestCurateSkipsALockedBook(t *testing.T) {
	db, id, epub := curateFixture(t, dreamParkEN)
	if err := db.SetEnrichmentLocked(id, true); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(epub)
	calls := 0
	s := &Server{db: db, curate: stubLookup(dreamParkMatch("eng", ""), normalize.ConfidenceExact, nil, &calls)}

	res := s.curateBook(nil, id)
	if res.Skipped != "locked" {
		t.Errorf("result %q, want skipped: locked", res.summary())
	}
	if calls != 0 {
		t.Errorf("a locked book was looked up %d time(s)", calls)
	}
	if after, _ := os.ReadFile(epub); !bytes.Equal(before, after) {
		t.Error("a locked book's EPUB was modified")
	}
}

func TestCurateHoldsANonExactMatch(t *testing.T) {
	db, id, epub := curateFixture(t, dreamParkEN)
	before, _ := os.ReadFile(epub)
	calls := 0
	s := &Server{db: db, curate: stubLookup(dreamParkMatch("eng", ""), normalize.ConfidenceMedium, nil, &calls)}

	res := s.curateBook(nil, id)
	if len(res.Wrote) != 0 || res.Held == "" {
		t.Fatalf("want held, nothing written: %s", res.summary())
	}
	if after, _ := os.ReadFile(epub); !bytes.Equal(before, after) {
		t.Error("EPUB modified on a medium match")
	}
	// Stored for a person to decide on, and still flagged after the rescore.
	props, _ := db.GetProposals(id, true)
	if len(props) == 0 {
		t.Error("medium match left no proposals for review")
	}
	assertFlagged(t, db, id, "needs_review:medium")
}

// assertFlagged checks the review marker survived to the database: the
// rescore at the end of curation rewrites review_flags wholesale.
func assertFlagged(t *testing.T, db *database.DB, id int, flag string) {
	t.Helper()
	enr, err := db.GetEnrichment(id)
	if err != nil || enr == nil {
		t.Fatalf("no enrichment row: %v", err)
	}
	if !strings.Contains(","+enr.ReviewFlags+",", ","+flag+",") {
		t.Errorf("review_flags = %q, want it to include %q", enr.ReviewFlags, flag)
	}
}

// The motivating case: a German translation matches the English edition on
// title and author. Its blurb is not an improvement.
func TestCurateHoldsAMatchInAnotherLanguage(t *testing.T) {
	db, id, epub := curateFixture(t, strings.Replace(dreamParkEN, ">en<", ">de<", 1))
	before, _ := os.ReadFile(epub)
	calls := 0
	s := &Server{db: db, curate: stubLookup(dreamParkMatch("eng", ""), normalize.ConfidenceExact, nil, &calls)}

	res := s.curateBook(nil, id)
	if len(res.Wrote) != 0 || !strings.Contains(res.Held, "de") {
		t.Fatalf("want held for language: %s", res.summary())
	}
	if after, _ := os.ReadFile(epub); !bytes.Equal(before, after) {
		t.Error("EPUB modified despite a language mismatch")
	}
	assertFlagged(t, db, id, "needs_review:language")
}

// A book declaring no language gets the two-letter code an EPUB uses, not
// Open Library's MARC code.
func TestCurateWritesLanguageInEPUBForm(t *testing.T) {
	meta := `<dc:title>Dream Park</dc:title><dc:creator>Larry Niven</dc:creator><dc:identifier id="u">uuid-1</dc:identifier>`
	db, id, epub := curateFixture(t, meta)
	calls := 0
	s := &Server{db: db, curate: stubLookup(dreamParkMatch("ger", ""), normalize.ConfidenceExact, nil, &calls)}

	res := s.curateBook(nil, id)
	if !contains(res.Wrote, "language") {
		t.Fatalf("language not written: %s", res.summary())
	}
	if got := liveOf(t, epub).Language; got != "de" {
		t.Errorf("EPUB language = %q, want de", got)
	}
}

// An agreeing ISBN names the edition itself, so a language field that
// disagrees (or is coded differently) is not a reason to hold.
func TestCurateTrustsAnAgreeingISBNOverLanguage(t *testing.T) {
	meta := `<dc:title>Dream Park</dc:title><dc:creator>Larry Niven</dc:creator>` +
		`<dc:identifier id="u">urn:isbn:9780441166608</dc:identifier><dc:language>de</dc:language>`
	db, id, epub := curateFixture(t, meta)
	calls := 0
	s := &Server{db: db, curate: stubLookup(dreamParkMatch("eng", "9780441166608"), normalize.ConfidenceExact, nil, &calls)}

	res := s.curateBook(nil, id)
	if !contains(res.Wrote, "description") {
		t.Fatalf("ISBN-identified match not written: %s", res.summary())
	}
	if liveOf(t, epub).Description == "" {
		t.Error("EPUB description still empty")
	}
}

// An upstream refusal says nothing about the book: nothing is written and the
// book is left unstamped so the next attempt retries it.
func TestCurateLeavesAnInconclusiveLookupUnstamped(t *testing.T) {
	db, id, _ := curateFixture(t, dreamParkEN)
	calls := 0
	s := &Server{db: db, curate: stubLookup(nil, normalize.ConfidenceNone,
		&upstreamError{Status: http.StatusBadGateway}, &calls)}

	res := s.curateBook(nil, id)
	if !strings.HasPrefix(res.Match, "inconclusive") {
		t.Errorf("match = %q, want inconclusive", res.Match)
	}
	enr, _ := db.GetEnrichment(id)
	if enr != nil && !enr.AttemptedAt.IsZero() {
		t.Error("inconclusive lookup stamped the book as attempted")
	}
}

// An importer that fires twice for one import must not pay twice.
func TestCurateSkipsABookJustLookedUp(t *testing.T) {
	db, id, _ := curateFixture(t, dreamParkEN)
	if err := db.MarkEnrichmentAttempted(id, time.Now().UTC().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	calls := 0
	s := &Server{db: db, curate: stubLookup(dreamParkMatch("eng", ""), normalize.ConfidenceExact, nil, &calls)}

	if res := s.curateBook(nil, id); !strings.Contains(res.Skipped, "looked up") || calls != 0 {
		t.Errorf("result %q after %d lookup(s), want skipped without a lookup", res.summary(), calls)
	}
}

func jpegBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h)), nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func coverHooks(t *testing.T, fetched *int) *curateHooks {
	return &curateHooks{
		lookup: func(*http.Client, normalize.MatchInput, string) (*metadataCandidate, normalize.Confidence, error) {
			return nil, normalize.ConfidenceNone, nil
		},
		covers: func(*http.Client, string) []coverCandidate {
			return []coverCandidate{{Source: "openlibrary", ImageURL: "https://covers.example/x.jpg", Width: 600, Height: 900, Remote: true}}
		},
		fetch: func(string) ([]byte, error) {
			*fetched++
			return jpegBytes(t, 600, 900), nil
		},
	}
}

const dreamParkISBN = `<dc:title>Dream Park</dc:title><dc:creator>Larry Niven</dc:creator>` +
	`<dc:identifier id="u">urn:isbn:9780441166608</dc:identifier><dc:language>en</dc:language>`

// coveredBook is a Calibre-style EPUB 2 book: a <meta name="cover"> naming a
// manifest item, and a title page that shows the image by path -- the shape
// whose cover page the old normalising write broke.
func coveredBook(t *testing.T) (*database.DB, int, string) {
	return curateFixtureWith(t,
		dreamParkISBN+`<meta name="cover" content="cover"/>`,
		`<item id="cover" href="cover.jpeg" media-type="image/jpeg"/><item id="tp" href="titlepage.xhtml" media-type="application/xhtml+xml"/>`,
		map[string][]byte{
			"cover.jpeg":      jpegBytes(t, 100, 150),
			"titlepage.xhtml": []byte(`<html><body><img src="cover.jpeg"/></body></html>`),
		})
}

func readEntry(t *testing.T, epub, name string) []byte {
	t.Helper()
	r, err := zip.OpenReader(epub)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, f := range r.File {
		if f.Name == name {
			rc, _ := f.Open()
			defer rc.Close()
			b, _ := io.ReadAll(rc)
			return b
		}
	}
	return nil
}

func TestCurateReplacesAFlaggedCoverInPlace(t *testing.T) {
	db, id, epub := coveredBook(t)
	if err := db.SaveEnrichmentScore(id, 40, normalize.ReviewThinCover); err != nil {
		t.Fatal(err)
	}
	opfBefore := readEntry(t, epub, "content.opf")
	pageBefore := readEntry(t, epub, "titlepage.xhtml")
	fetched := 0
	s := &Server{db: db, curate: coverHooks(t, &fetched)}

	res := s.curateBook(nil, id)
	if !strings.HasPrefix(res.Cover, "replaced") {
		t.Fatalf("cover %q, want replaced", res.Cover)
	}
	// Same entry, new pixels: the title page's reference still resolves.
	img, _, err := image.DecodeConfig(bytes.NewReader(readEntry(t, epub, "cover.jpeg")))
	if err != nil {
		t.Fatalf("cover.jpeg missing or unreadable after replace: %v", err)
	}
	if img.Width != 600 || img.Height != 900 {
		t.Errorf("cover.jpeg is %dx%d, want the new 600x900", img.Width, img.Height)
	}
	if readEntry(t, epub, "cover.jpg") != nil {
		t.Error("a second cover entry was added instead of replacing in place")
	}
	if !bytes.Equal(opfBefore, readEntry(t, epub, "content.opf")) {
		t.Error("the OPF changed; an in-place replace must not touch it")
	}
	if !bytes.Equal(pageBefore, readEntry(t, epub, "titlepage.xhtml")) {
		t.Error("the title page changed")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(epub), "cover.jpg")); err != nil {
		t.Errorf("no sibling cover.jpg: %v", err)
	}
	if w, h := normalize.CoverDimensions("./data/covers/" + strconv.Itoa(id) + ".jpg"); w != 600 || h != 900 {
		t.Errorf("cached cover is %dx%d, want 600x900", w, h)
	}
}

// Inventing a cover means editing the manifest; unattended, it is refused.
func TestCurateWillNotAddACoverToABookWithout(t *testing.T) {
	db, id, epub := curateFixture(t, dreamParkISBN)
	if err := db.SaveEnrichmentScore(id, 40, normalize.ReviewNoCover); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(epub)
	fetched := 0
	s := &Server{db: db, curate: coverHooks(t, &fetched)}

	res := s.curateBook(nil, id)
	if !strings.HasPrefix(res.Cover, "unchanged") {
		t.Errorf("cover %q, want unchanged", res.Cover)
	}
	if after, _ := os.ReadFile(epub); !bytes.Equal(before, after) {
		t.Error("EPUB modified though it declares no cover")
	}
}

func TestCurateLeavesAnUnflaggedCoverAlone(t *testing.T) {
	db, id, epub := curateFixture(t, dreamParkISBN)
	if err := db.SaveEnrichmentScore(id, 80, normalize.ReviewNoDescription); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(epub)
	fetched := 0
	s := &Server{db: db, curate: coverHooks(t, &fetched)}

	res := s.curateBook(nil, id)
	if !strings.HasPrefix(res.Cover, "unchanged") || fetched != 0 {
		t.Errorf("cover %q with %d fetch(es), want untouched", res.Cover, fetched)
	}
	if after, _ := os.ReadFile(epub); !bytes.Equal(before, after) {
		t.Error("EPUB modified though the cover was not flagged")
	}
}

// Without an ISBN only a title search could find art, and that can be any
// edition's. Unattended, that is not good enough.
func TestCurateWillNotReplaceACoverWithoutAnISBN(t *testing.T) {
	db, id, _ := curateFixture(t, dreamParkEN)
	if err := db.SaveEnrichmentScore(id, 40, normalize.ReviewThinCover); err != nil {
		t.Fatal(err)
	}
	fetched := 0
	s := &Server{db: db, curate: coverHooks(t, &fetched)}

	if res := s.curateBook(nil, id); !strings.Contains(res.Cover, "no ISBN") || fetched != 0 {
		t.Errorf("cover %q with %d fetch(es), want refused for lack of an ISBN", res.Cover, fetched)
	}
}

func TestCuratesEventOnlyForNewFiles(t *testing.T) {
	for event, want := range map[string]bool{
		"Download": true, "download": true, "Upgrade": true, "BookFileImport": true,
		"Rename": false, "Retag": false, "BookRetag": false, "BookFileDelete": false,
		"BookDelete": false, "Test": false, "": false,
	} {
		if got := curatesEvent(event); got != want {
			t.Errorf("curatesEvent(%q) = %t, want %t", event, got, want)
		}
	}
}

func TestCurationCanBeSwitchedOff(t *testing.T) {
	for v, want := range map[string]bool{"": true, "on": true, "off": false, "0": false, "false": false, "OFF": false} {
		t.Setenv("WEBHOOK_CURATE", v)
		if got := curationEnabled(); got != want {
			t.Errorf("WEBHOOK_CURATE=%q: enabled %t, want %t", v, got, want)
		}
	}
}

func TestLanguageHold(t *testing.T) {
	cases := []struct {
		book, isbn string
		cand       metadataCandidate
		hold       bool
	}{
		{"en", "", metadataCandidate{Language: "eng"}, false},
		{"en-US", "", metadataCandidate{Language: "en"}, false},
		{"de", "", metadataCandidate{Language: "ger"}, false},
		{"de", "", metadataCandidate{Language: "eng"}, true},
		{"de", "", metadataCandidate{}, true},
		{"", "", metadataCandidate{Language: "eng"}, false},
		{"de", "9783423451215", metadataCandidate{Language: "eng", Identifier: "9783423451215"}, false},
		{"de", "9783423451215", metadataCandidate{Language: "eng", Identifier: "9780000000000"}, true},
	}
	for _, c := range cases {
		got := languageHold(c.book, c.isbn, &c.cand) != ""
		if got != c.hold {
			t.Errorf("languageHold(%q, %q, %+v) held=%t, want %t", c.book, c.isbn, c.cand, got, c.hold)
		}
	}
}

// The importer can only send the token in the URL; the log must not keep it.
func TestTokenIsLiftedOutOfTheLoggedURL(t *testing.T) {
	var sawURI, sawHeader string
	h := liftTokenFromQuery(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawURI, sawHeader = r.RequestURI, r.Header.Get("X-Webhook-Token")
	}))
	r := httptest.NewRequest(http.MethodPost, "/api/admin/webhook/importer?token=s3cret&x=1", nil)
	h.ServeHTTP(httptest.NewRecorder(), r)

	if strings.Contains(sawURI, "s3cret") {
		t.Errorf("token still in the request URI: %q", sawURI)
	}
	if !strings.Contains(sawURI, "x=1") {
		t.Errorf("other query parameters lost: %q", sawURI)
	}
	if sawHeader != "s3cret" {
		t.Errorf("header = %q, want the lifted token", sawHeader)
	}
}

// End to end through the router: the token in the URL still authenticates,
// an import queues curation, and the curation runs.
func TestWebhookImportQueuesAndRunsCuration(t *testing.T) {
	db, id, epub := curateFixture(t, dreamParkEN)
	t.Setenv("WEBHOOK_TOKEN", "tok")
	t.Setenv("ENRICH_RATE_MS", "1")
	calls := 0
	s := &Server{db: db, curate: stubLookup(dreamParkMatch("eng", ""), normalize.ConfidenceExact, nil, &calls)}
	router := s.Router()

	post := func(event string) *httptest.ResponseRecorder {
		body := `{"eventType":"` + event + `","bookFiles":[{"path":"/ebooks/Larry Niven/Dream Park/Dream Park.epub"}]}`
		r := httptest.NewRequest(http.MethodPost, "/api/admin/webhook/importer?token=tok", strings.NewReader(body))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, r)
		return rec
	}

	if rec := post("Rename"); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "curation_queued") {
		t.Fatalf("rename: %d %s, want indexed without curation", rec.Code, rec.Body.String())
	}

	rec := post("Download")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"curation_queued":[`+strconv.Itoa(id)+`]`) {
		t.Fatalf("download: %d %s, want book %d queued", rec.Code, rec.Body.String(), id)
	}

	// Wait for the worker to finish entirely -- it rescores and stamps after
	// writing -- so it is not still using the temp dir when the test ends.
	q := s.curateQueueState()
	deadline := time.Now().Add(5 * time.Second)
	for {
		q.mu.Lock()
		busy := q.running
		q.mu.Unlock()
		if !busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("curation did not finish within 5s")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if liveOf(t, epub).Description == "" {
		t.Error("curation did not write the description")
	}
}

// Only the webhook's query string is rewritten.
func TestTokenIsLiftedOnlyOnTheWebhookRoute(t *testing.T) {
	var sawURI string
	h := liftTokenFromQuery(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { sawURI = r.RequestURI }))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/books?token=abc", nil))
	if !strings.Contains(sawURI, "token=abc") {
		t.Errorf("another route's query was rewritten: %q", sawURI)
	}
}
