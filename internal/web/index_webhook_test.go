package web

import (
	"archive/zip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ab0oo/gopds/internal/scanner"
)

func postWebhook(t *testing.T, s *Server, body, token string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/api/admin/webhook/importer", strings.NewReader(body))
	if token != "" {
		r.Header.Set("X-Webhook-Token", token)
	}
	rec := httptest.NewRecorder()
	s.HandleImporterWebhook(rec, r)
	return rec
}

// An endpoint that mutates the catalogue must not be open by default.
func TestImporterWebhookRefusedWhenTokenUnset(t *testing.T) {
	t.Setenv("WEBHOOK_TOKEN", "")
	s := &Server{}
	rec := postWebhook(t, s, `{"eventType":"Test"}`, "anything")
	if rec.Code != http.StatusForbidden {
		t.Errorf("status %d, want 403 when WEBHOOK_TOKEN is unset", rec.Code)
	}
}

func TestImporterWebhookRejectsWrongToken(t *testing.T) {
	t.Setenv("WEBHOOK_TOKEN", "correct-horse")
	s := &Server{}
	for _, tok := range []string{"", "wrong", "correct-hors"} {
		rec := postWebhook(t, s, `{"eventType":"Test"}`, tok)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("token %q: status %d, want 401", tok, rec.Code)
		}
	}
}

// The importer will not let you save a connection whose Test fails.
func TestImporterWebhookAnswersTheTestEvent(t *testing.T) {
	t.Setenv("WEBHOOK_TOKEN", "tok")
	s := &Server{}
	rec := postWebhook(t, s, `{"eventType":"Test"}`, "tok")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 so the connection can be saved: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["ok"] != true {
		t.Errorf("body = %s, want ok:true", rec.Body.String())
	}
}

// Events with no file paths (author added, health issue) must not look like a
// broken integration in the importer's log.
func TestImporterWebhookAcceptsPathlessEvents(t *testing.T) {
	t.Setenv("WEBHOOK_TOKEN", "tok")
	s := &Server{}
	rec := postWebhook(t, s, `{"eventType":"HealthIssue","level":"warning"}`, "tok")
	if rec.Code != http.StatusOK {
		t.Errorf("status %d, want 200: %s", rec.Code, rec.Body.String())
	}
}

// The *arr family puts paths in several places and renames report both the old
// and the new one. Extraction has to be tolerant rather than schema-bound.
func TestCollectWebhookPathsFindsEveryShape(t *testing.T) {
	payload := `{
	  "eventType": "Rename",
	  "author": {"path": "/ebooks/Larry Niven", "authorName": "Larry Niven"},
	  "book": {"title": "Ringworld"},
	  "bookFiles": [
	    {"path": "/ebooks/Larry Niven/Ringworld/new.epub", "quality": "EPUB"}
	  ],
	  "renamedBookFiles": [
	    {"path": "/ebooks/Larry Niven/Ringworld/new.epub",
	     "previousPath": "/ebooks/Larry Niven/Ringworld/old.epub"}
	  ],
	  "deletedFiles": [{"path": "/ebooks/Larry Niven/Gone/gone.mobi"}],
	  "notAFile": {"path": "/ebooks/Larry Niven"}
	}`
	var doc any
	if err := json.Unmarshal([]byte(payload), &doc); err != nil {
		t.Fatal(err)
	}
	var got []string
	collectWebhookPaths(doc, &got)

	want := map[string]bool{
		"/ebooks/Larry Niven/Ringworld/new.epub": false,
		"/ebooks/Larry Niven/Ringworld/old.epub": false,
		"/ebooks/Larry Niven/Gone/gone.mobi":     false,
	}
	for _, g := range got {
		if _, ok := want[g]; !ok {
			t.Errorf("picked up a non-book path: %q", g)
			continue
		}
		want[g] = true
	}
	for p, seen := range want {
		if !seen {
			t.Errorf("missed %q", p)
		}
	}
	// author.path is a directory and must not be indexed as a book
	for _, g := range got {
		if g == "/ebooks/Larry Niven" {
			t.Error("author directory was collected as a book file")
		}
	}
}

func TestLooksLikeBookFile(t *testing.T) {
	for _, p := range []string{"a.epub", "A.EPUB", "b.mobi", "c.azw3", "d.pdf"} {
		if !looksLikeBookFile(p) {
			t.Errorf("%q should look like a book", p)
		}
	}
	for _, p := range []string{"/ebooks/Author", "cover.jpg", "metadata.opf", ""} {
		if looksLikeBookFile(p) {
			t.Errorf("%q should not look like a book", p)
		}
	}
}

// A targeted index must not race a library scan for SQLite's single writer.
func TestIndexRefusesWhileAScanIsRunning(t *testing.T) {
	s := &Server{}
	s.rebuildState.Running = true
	r := httptest.NewRequest(http.MethodPost, "/api/admin/index",
		strings.NewReader(`{"paths":["a/b.epub"]}`))
	rec := httptest.NewRecorder()
	s.HandleIndexPaths(rec, r)
	if rec.Code != http.StatusConflict {
		t.Errorf("status %d, want 409 while a scan holds the writer", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("409 should tell the caller when to retry")
	}
}

func TestIndexRejectsEmptyRequest(t *testing.T) {
	s := &Server{}
	r := httptest.NewRequest(http.MethodPost, "/api/admin/index", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	s.HandleIndexPaths(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status %d, want 400", rec.Code)
	}
}

// GET /api/admin/capabilities claims to describe the admin surface. An
// endpoint missing from it makes that claim false, and the point of the
// endpoint is to be what a caller can trust without reading the source. Two
// endpoints were added during this work and one was left out of it.
func TestCapabilitiesDeclaresEveryAdminWriteEndpoint(t *testing.T) {
	db, _, _ := agentFixture(t, coAuthored)
	s := &Server{db: db}
	rec := httptest.NewRecorder()
	s.HandleCapabilities(rec, httptest.NewRequest(http.MethodGet, "/api/admin/capabilities", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Endpoints []struct {
			Method string `json:"method"`
			Path   string `json:"path"`
		} `json:"endpoints"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	declared := map[string]bool{}
	for _, e := range resp.Endpoints {
		declared[e.Method+" "+e.Path] = true
	}
	for _, want := range []string{
		"POST /api/admin/index",
		"POST /api/admin/webhook/importer",
		"POST /api/admin/restore-metadata",
		"POST /api/admin/covers/fill",
		"POST /api/admin/rescan",
		"POST /api/admin/enrich/apply",
	} {
		if !declared[want] {
			t.Errorf("capabilities does not declare %s", want)
		}
	}
}

// A partial PUT must not destroy the fields it did not mention.
//
// This is the bug that wiped dc:description, dc:language, dc:date and
// dc:publisher from real books: value-typed request fields made an absent key
// and an explicit "" identical, so everything the caller never filled in
// looked deliberately cleared -- and the write guard exempts deliberate
// clears, so it stood down exactly where it was needed.
func TestPartialPutLeavesUnmentionedFieldsAlone(t *testing.T) {
	const rich = `<dc:title>Dragonflight</dc:title>` +
		`<dc:creator opf:role="aut">Anne McCaffrey</dc:creator>` +
		`<dc:identifier id="uuid_id" opf:scheme="uuid">abc-123</dc:identifier>` +
		`<dc:language>en-GB</dc:language>` +
		`<dc:publisher>Del Rey</dc:publisher>` +
		`<dc:date opf:event="publication">1968-07-01</dc:date>` +
		`<dc:description>A dragon rider of Pern.</dc:description>`

	db, id, epub := agentFixture(t, rich)
	s := &Server{db: db}

	// exactly the shape that caused the damage: title, author, series only
	rec := call(t, s.HandleUpdateMetadata, http.MethodPut,
		`{"title":"Dragonflight","author":"Anne McCaffrey","series":"Pern","series_index":"1"}`, id)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}

	live, err := scanner.ExtractLiveMetadata(epub)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ field, got, want string }{
		{"language", live.Language, "en-GB"},
		{"publisher", live.Publisher, "Del Rey"},
		{"date", live.Date, "1968-07-01"},
		{"description", live.Description, "A dragon rider of Pern."},
	} {
		if c.got != c.want {
			t.Errorf("dc:%s = %q after a PUT that never mentioned it; want %q", c.field, c.got, c.want)
		}
	}
	if live.Series != "Pern" {
		t.Errorf("series = %q, want Pern -- the field that WAS sent should have been written", live.Series)
	}
}

// Clearing must still work, because the editor empties a box and expects the
// field gone. Sending "" is how you say it.
func TestExplicitEmptyStillClears(t *testing.T) {
	const rich = `<dc:title>Dragonflight</dc:title>` +
		`<dc:creator>Anne McCaffrey</dc:creator>` +
		`<dc:identifier id="uuid_id">abc-123</dc:identifier>` +
		`<dc:publisher>Del Rey</dc:publisher>`

	db, id, epub := agentFixture(t, rich)
	s := &Server{db: db}
	rec := call(t, s.HandleUpdateMetadata, http.MethodPut,
		`{"title":"Dragonflight","author":"Anne McCaffrey","publisher":""}`, id)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	live, err := scanner.ExtractLiveMetadata(epub)
	if err != nil {
		t.Fatal(err)
	}
	if live.Publisher != "" {
		t.Errorf("publisher = %q; an explicitly empty field must still clear", live.Publisher)
	}
}

// The guarantee that matters for our own code: the exemption is only ever what
// the caller declared. Nothing is inferred from a field being empty.
func TestClearExemptionIsDeclaredNotInferred(t *testing.T) {
	empty := ""
	req := metadataRequest{Title: &empty, Publisher: nil}
	declared := req.declaredRemovals()
	if _, ok := declared["title"]; !ok {
		t.Error("a field sent as empty should be exempt")
	}
	if _, ok := declared["publisher"]; ok {
		t.Error("a field never sent must NOT be exempt -- that inference is the bug")
	}
	for _, tag := range []string{"language", "date", "description", "subject", "creator"} {
		if _, ok := declared[tag]; ok {
			t.Errorf("%q was never sent yet is exempt", tag)
		}
	}

	// A field sent with ordinary text removes nothing, so it must not be
	// declared either: the guard stays fully in force on it.
	text := "Tor"
	if _, ok := (metadataRequest{Publisher: &text}).declaredRemovals()["publisher"]; ok {
		t.Error("a field sent with a value is exempt from the no-loss rule")
	}

	// A repeated field sent as a list carries the count the caller asked for.
	list := []string{"Fantasy", "Dragons"}
	if n, ok := (metadataRequest{Subjects: &list}).declaredRemovals()["subject"]; !ok || n != 2 {
		t.Errorf("subject declaration = (%d, %v); want (2, true)", n, ok)
	}

	// PATCH answers the same question the same way.
	if _, ok := (metadataPatchRequest{Title: &empty}).declaredRemovals()["title"]; !ok {
		t.Error("PATCH cannot declare a clear, so a deliberate clear is impossible there")
	}
}

// Renaming the primary author of a co-authored book has to take effect, and
// has to leave the co-author alone.
//
// It used to do neither: PUT handed the live dc:creator list back to the
// writer, the list outvotes the single `author` field there, and the rename
// was silently discarded behind a 200 OK. 588 books in a 3,836-book library
// declare two or more creators, and the editor shows only the first, so this
// was the normal way to edit one of them.
func TestRenamingThePrimaryAuthorOfACoAuthoredBook(t *testing.T) {
	const coauthored = `<dc:title>Flare</dc:title>` +
		`<dc:creator opf:role="aut" opf:file-as="Zelazny, Roger">Roger Zelazny</dc:creator>` +
		`<dc:creator opf:role="aut" opf:file-as="Thomas, Thomas T.">Tomas T. Thomas</dc:creator>` +
		`<dc:identifier id="uuid_id">urn:uuid:flare</dc:identifier>` +
		`<dc:language>en</dc:language>`

	db, id, epub := agentFixture(t, coauthored)
	s := &Server{db: db}

	// The same name back again: nothing should move at all.
	rec := call(t, s.HandleUpdateMetadata, http.MethodPut, `{"author":"Roger Zelazny"}`, id)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	live, err := scanner.ExtractLiveMetadata(epub)
	if err != nil {
		t.Fatal(err)
	}
	if len(live.Authors) != 2 {
		t.Fatalf("authors = %v; a no-op rename lost a creator", live.Authors)
	}

	rec = call(t, s.HandleUpdateMetadata, http.MethodPut, `{"author":"Roger Joseph Zelazny"}`, id)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	live, err = scanner.ExtractLiveMetadata(epub)
	if err != nil {
		t.Fatal(err)
	}
	if len(live.Authors) != 2 {
		t.Fatalf("authors = %v; want both still present", live.Authors)
	}
	if live.Authors[0] != "Roger Joseph Zelazny" {
		t.Errorf("primary author = %q; the edit was discarded", live.Authors[0])
	}
	if live.Authors[1] != "Tomas T. Thomas" {
		t.Errorf("co-author = %q; want it untouched", live.Authors[1])
	}

	// And the co-author keeps the attributes it came with.
	if opf := readOPF(t, epub); !strings.Contains(opf, `opf:file-as="Thomas, Thomas T."`) {
		t.Errorf("the co-author lost opf:file-as:\n%s", opf)
	}
}

// readOPF pulls the package document out of an EPUB for assertions that need
// the markup itself, not the parsed view of it.
func readOPF(t *testing.T, epubPath string) string {
	t.Helper()
	r, err := zip.OpenReader(epubPath)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, f := range r.File {
		if !strings.HasSuffix(strings.ToLower(f.Name), ".opf") {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close()
		b, err := io.ReadAll(rc)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	t.Fatalf("no package document in %s", epubPath)
	return ""
}
