// SPDX-License-Identifier: MIT

package web

import (
	"archive/zip"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ab0oo/gopds/internal/database"
	"github.com/go-chi/chi/v5"
)

// agentFixture builds a one-book library with a co-authored EPUB.
func agentFixture(t *testing.T, metadataInner string) (*database.DB, int, string) {
	t.Helper()
	t.Setenv("CATEGORY_SOURCE", "subject")
	dir := t.TempDir()
	t.Setenv("BOOK_PATH", dir)

	db, err := database.New(filepath.Join(dir, "gopds.db"))
	if err != nil {
		t.Fatal(err)
	}

	epub := filepath.Join(dir, "book.epub")
	f, err := os.Create(epub)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, body := range map[string]string{
		"mimetype":               "application/epub+zip",
		"META-INF/container.xml": `<container><rootfiles><rootfile full-path="content.opf"/></rootfiles></container>`,
		"content.opf": `<package xmlns="http://www.idpf.org/2007/opf" version="2.0"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/">` +
			metadataInner + `</metadata></package>`,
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

func call(t *testing.T, h http.HandlerFunc, method, body string, id int) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "/x", strings.NewReader(body))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", strconv.Itoa(id))
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

const coAuthored = `<dc:title>Dream Park</dc:title>` +
	`<dc:creator opf:role="aut">Larry Niven</dc:creator><dc:creator>Steven Barnes</dc:creator>` +
	`<dc:identifier id="ISBN">0441166601</dc:identifier><dc:identifier>uuid-xyz</dc:identifier>`

// PATCH must leave untouched fields alone -- including the co-author and the
// second identifier, which a PUT round-trip through single-value fields loses.
func TestPatchMetadataKeepsUntouchedFields(t *testing.T) {
	db, id, epub := agentFixture(t, coAuthored)
	s := &Server{db: db}

	rec := call(t, s.HandlePatchMetadata, http.MethodPatch, `{"subjects":["Science Fiction"]}`, id)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}

	raw, err := os.ReadFile(epub)
	if err != nil {
		t.Fatal(err)
	}
	_ = raw
	var resp struct {
		Changed  map[string]fieldChange `json:"changed"`
		Metadata struct {
			Title       string   `json:"title"`
			Authors     []string `json:"authors"`
			Identifiers []string `json:"identifiers"`
			Subjects    []string `json:"subjects"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Metadata.Authors) != 2 {
		t.Errorf("authors = %v, want both preserved", resp.Metadata.Authors)
	}
	if len(resp.Metadata.Identifiers) != 2 {
		t.Errorf("identifiers = %v, want both preserved", resp.Metadata.Identifiers)
	}
	if resp.Metadata.Title != "Dream Park" {
		t.Errorf("title changed to %q", resp.Metadata.Title)
	}
	if _, ok := resp.Changed["subjects"]; !ok {
		t.Errorf("subjects not reported as changed: %v", resp.Changed)
	}
}

// A dry run must report the diff and leave the file byte-identical.
func TestPatchMetadataDryRunWritesNothing(t *testing.T) {
	db, id, epub := agentFixture(t, coAuthored)
	s := &Server{db: db}

	before, err := os.ReadFile(epub)
	if err != nil {
		t.Fatal(err)
	}
	rec := call(t, s.HandlePatchMetadata, http.MethodPatch,
		`{"description":"A murder in a theme park.","dry_run":true}`, id)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	after, err := os.ReadFile(epub)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Error("dry run modified the file")
	}

	var resp struct {
		DryRun  bool                   `json:"dry_run"`
		Changed map[string]fieldChange `json:"changed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.DryRun {
		t.Error("response not flagged as a dry run")
	}
	if _, ok := resp.Changed["description"]; !ok {
		t.Errorf("dry run did not report the description change: %v", resp.Changed)
	}
}

// An empty title is refused rather than written.
func TestPatchMetadataRejectsEmptyTitle(t *testing.T) {
	db, id, _ := agentFixture(t, coAuthored)
	s := &Server{db: db}
	rec := call(t, s.HandlePatchMetadata, http.MethodPatch, `{"title":"  "}`, id)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

// Writes report what moved, so verification is a response field.
func TestUpdateMetadataReportsChanges(t *testing.T) {
	db, id, _ := agentFixture(t, coAuthored)
	s := &Server{db: db}
	rec := call(t, s.HandleUpdateMetadata, http.MethodPut,
		`{"title":"Dream Park","authors":["Larry Niven","Steven Barnes"],"subjects":["Science Fiction"]}`, id)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Changed   map[string]fieldChange `json:"changed"`
		Applied   []string               `json:"applied_fields"`
		Unchanged []string               `json:"unchanged_fields"`
		Bytes     *fieldChange           `json:"bytes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if _, ok := resp.Changed["subjects"]; !ok {
		t.Errorf("subjects not reported: %v", resp.Changed)
	}
	if !contains(resp.Unchanged, "title") {
		t.Errorf("title should be reported unchanged: %v", resp.Unchanged)
	}
	if resp.Bytes == nil {
		t.Error("byte size change not reported")
	}
}

// Stored proposals survive the run that made them and can be applied
// selectively, filling gaps only.
func TestEnrichApplyWritesStoredProposals(t *testing.T) {
	db, id, _ := agentFixture(t, coAuthored)
	s := &Server{db: db}

	now := time.Now().UTC()
	if err := db.SaveProposals([]database.Proposal{
		{BookID: id, Field: "description", New: "A murder in a theme park.", Source: "openlibrary", Confidence: "exact"},
		{BookID: id, Field: "subjects", New: "Fiction, Science Fiction", Source: "openlibrary", Confidence: "exact"},
		{BookID: id, Field: "identifier", New: "9999999999", Source: "openlibrary", Confidence: "exact"},
	}, now); err != nil {
		t.Fatal(err)
	}

	rec := call(t, s.HandleEnrichApply, http.MethodPost,
		`{"apply":[{"book_id":`+strconv.Itoa(id)+`}]}`, id)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Changed int `json:"books_changed"`
		Results []struct {
			Written []string          `json:"written"`
			Report  map[string]string `json:"report"`
		} `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Changed != 1 {
		t.Fatalf("expected 1 book changed, got %d: %s", resp.Changed, rec.Body.String())
	}
	written := resp.Results[0].Written
	if !contains(written, "description") || !contains(written, "subjects") {
		t.Errorf("expected description and subjects written, got %v", written)
	}
	// The book already carries an ISBN, so the proposed identifier is a
	// gap-fill that must be refused.
	if contains(written, "identifier") {
		t.Errorf("identifier overwrote an existing value: %v", written)
	}
	if got := resp.Results[0].Report["identifier"]; !strings.Contains(got, "already set") {
		t.Errorf("identifier report = %q, want 'already set'", got)
	}

	// Applied proposals drop out of the pending list.
	pending, err := db.GetProposals(id, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pending {
		if p.Field == "description" || p.Field == "subjects" {
			t.Errorf("%s still pending after apply", p.Field)
		}
	}
}

func TestEnrichApplyDryRunWritesNothing(t *testing.T) {
	db, id, epub := agentFixture(t, coAuthored)
	s := &Server{db: db}
	if err := db.SaveProposals([]database.Proposal{
		{BookID: id, Field: "description", New: "Preview only.", Confidence: "exact"},
	}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(epub)
	rec := call(t, s.HandleEnrichApply, http.MethodPost,
		`{"dry_run":true,"apply":[{"book_id":`+strconv.Itoa(id)+`}]}`, id)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	after, _ := os.ReadFile(epub)
	if string(before) != string(after) {
		t.Error("dry run modified the file")
	}
	if pending, err := db.GetProposals(id, true); err != nil || len(pending) != 1 {
		t.Errorf("dry run consumed the proposal: %v %v", pending, err)
	}
}

func TestBookProposalsEndpoint(t *testing.T) {
	db, id, _ := agentFixture(t, coAuthored)
	s := &Server{db: db}
	if err := db.SaveProposals([]database.Proposal{
		{BookID: id, Field: "publisher", New: "Ace", Source: "googlebooks", Confidence: "exact"},
	}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	rec := call(t, s.HandleBookProposals, http.MethodGet, "", id)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Count     int `json:"count"`
		Proposals []struct {
			Field string `json:"field"`
			New   string `json:"new"`
		} `json:"proposals"`
		Live struct {
			Authors []string `json:"authors"`
		} `json:"live"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Count != 1 || resp.Proposals[0].Field != "publisher" {
		t.Errorf("unexpected proposals: %s", rec.Body.String())
	}
	if len(resp.Live.Authors) != 2 {
		t.Errorf("live metadata should expose both authors: %v", resp.Live.Authors)
	}
}

func TestCapabilitiesDescribesWriteTargets(t *testing.T) {
	db, _, _ := agentFixture(t, coAuthored)
	s := &Server{db: db}
	rec := call(t, s.HandleCapabilities, http.MethodGet, "", 0)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Endpoints []capabilityEndpoint `json:"endpoints"`
		Targets   map[string]string    `json:"write_targets"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Endpoints) == 0 || len(resp.Targets) == 0 {
		t.Fatal("capabilities document is empty")
	}
	// The distinction that previously required reading the source: cover
	// upgrade writes the cache, not the book.
	for _, e := range resp.Endpoints {
		if e.Path == "/api/admin/covers/upgrade" {
			if contains(e.Writes, "epub:cover") {
				t.Error("cover upgrade must not claim to write EPUBs")
			}
			if !contains(e.Writes, "cache:data/covers") {
				t.Errorf("cover upgrade should declare the cache: %v", e.Writes)
			}
		}
	}
}

// attempted_at lets a sweep skip books it has already looked up.
func TestBooksNeedingWorkSkipsAttempted(t *testing.T) {
	db, id, _ := agentFixture(t, coAuthored)
	if err := db.SaveEnrichmentScore(id, 10, "no_description"); err != nil {
		t.Fatal(err)
	}
	books, err := db.GetBooksNeedingWork(10, 0, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(books) != 1 {
		t.Fatalf("expected the book in the queue, got %d", len(books))
	}
	if err := db.MarkEnrichmentAttempted(id, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	books, err = db.GetBooksNeedingWork(10, 0, time.Now().UTC().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(books) != 0 {
		t.Errorf("recently attempted book was not skipped: %v", books)
	}
	// Offset pages past the head of the queue.
	books, err = db.GetBooksNeedingWork(10, 1, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(books) != 0 {
		t.Errorf("offset did not page past the only book: %v", books)
	}
}

func contains(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}
