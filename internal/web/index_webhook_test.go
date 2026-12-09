package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
