package web

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"

	"github.com/ab0oo/gopds/internal/scanner"
)

// indexRequest asks for specific books to be re-read instead of the library.
type indexRequest struct {
	Paths []string `json:"paths"`
	Path  string   `json:"path"`
	// Force defaults to true: a caller naming a path already knows it changed,
	// and the usual reason for naming one -- a rename -- leaves the
	// modification time untouched, so the incremental check would skip it.
	Force *bool `json:"force"`
}

type indexResponse struct {
	Requested int                    `json:"requested"`
	Indexed   int                    `json:"indexed"`
	Unchanged int                    `json:"unchanged"`
	Removed   int                    `json:"removed"`
	NotFound  int                    `json:"not_found"`
	Errors    int                    `json:"errors"`
	Results   []scanner.IndexOutcome `json:"results"`
	// CurationQueued lists books queued for upstream curation (webhook
	// imports only). Curation runs in the background after this response.
	CurationQueued []int `json:"curation_queued,omitempty"`
}

// HandleIndexPaths re-reads named books without walking the library.
//
// A full rescan re-reads 3,800 books to learn about one, and an incremental one
// skips a file whose modification time did not change -- which is exactly what
// a rename produces. This exists so an external importer can say what it
// touched.
func (s *Server) HandleIndexPaths(w http.ResponseWriter, r *http.Request) {
	var req indexRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	paths := req.Paths
	if strings.TrimSpace(req.Path) != "" {
		paths = append(paths, req.Path)
	}
	if len(paths) == 0 {
		http.Error(w, `expected {"paths":[...]} or {"path":"..."}`, http.StatusBadRequest)
		return
	}
	force := true
	if req.Force != nil {
		force = *req.Force
	}
	s.indexPathsOrConflict(w, paths, force, false)
}

// indexPathsOrConflict runs a targeted index unless a library-wide scan owns
// the database.
//
// Both hold a write transaction, and SQLite takes one writer at a time. A
// targeted index arriving mid-scan was measured waiting 7 seconds for the lock
// against a 5 second busy timeout, so this refuses up front with 409 rather
// than gambling on the race. The caller can retry; a webhook will fire again on
// the next event anyway.
func (s *Server) indexPathsOrConflict(w http.ResponseWriter, paths []string, force, curate bool) {
	s.rebuildMu.Lock()
	running := s.rebuildState.Running
	s.rebuildMu.Unlock()
	if running {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error":   "a library scan is running; the targeted index would contend for the database writer",
			"running": true,
		})
		return
	}

	sc := scanner.New(s.db)
	s.dbWriteMu.Lock()
	outcomes, err := sc.IndexPaths(libraryRoot(), paths, force)
	s.dbWriteMu.Unlock()
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	}

	resp := indexResponse{Requested: len(paths), Results: outcomes}
	for _, o := range outcomes {
		switch o.Action {
		case scanner.ActionIndexed:
			resp.Indexed++
		case scanner.ActionUnchanged:
			resp.Unchanged++
		case scanner.ActionRemoved:
			resp.Removed++
		case scanner.ActionNotFound:
			resp.NotFound++
		case scanner.ActionError:
			resp.Errors++
		}
	}
	if curate {
		ids := []int{}
		for _, o := range outcomes {
			// Unchanged counts too: a library scan may have reached the new
			// file first, and it still needs curating.
			if o.BookID > 0 && (o.Action == scanner.ActionIndexed || o.Action == scanner.ActionUnchanged) {
				ids = append(ids, o.BookID)
			}
		}
		resp.CurationQueued = s.enqueueCuration(ids)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// libraryRoot resolves BOOK_PATH the same way the scan job does, so a targeted
// index and a full scan always address the same library.
func libraryRoot() string {
	root := strings.TrimSpace(os.Getenv("BOOK_PATH"))
	if root == "" {
		root = "./books"
	}
	return root
}

// importerWebhookPath is the route an importer's Webhook connection calls.
const importerWebhookPath = "/api/admin/webhook/importer"

// bookFileExts are the extensions worth indexing out of a webhook payload.
var bookFileExts = []string{".epub", ".mobi", ".azw3", ".azw", ".pdf"}

func looksLikeBookFile(p string) bool {
	lower := strings.ToLower(p)
	for _, ext := range bookFileExts {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

// collectWebhookPaths pulls every book-file path out of an importer payload.
//
// The *arr family does not agree on where the path lives -- bookFiles[].path,
// bookFile.path, renamedBookFiles[].previousPath, deletedFiles[].path -- and
// the shape differs per event type and per fork. Rather than encode one
// schema and break on the next release, this walks the whole document and
// takes any string under a "path"-ish key that looks like a book file.
//
// previousPath matters as much as path: a rename reports both, and the old one
// is how the row that must be removed gets identified.
func collectWebhookPaths(v any, out *[]string) {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			lk := strings.ToLower(k)
			if s, ok := child.(string); ok {
				if (lk == "path" || lk == "previouspath" || lk == "sourcepath" ||
					lk == "relativepath" || lk == "previousrelativepath") && looksLikeBookFile(s) {
					*out = append(*out, s)
				}
				continue
			}
			collectWebhookPaths(child, out)
		}
	case []any:
		for _, child := range t {
			collectWebhookPaths(child, out)
		}
	}
}

// HandleImporterWebhook accepts a Webhook connection from an external importer
// and re-reads whatever it reports having touched.
//
// Authenticated by a shared token rather than a session, because a webhook
// cannot log in. With WEBHOOK_TOKEN unset the endpoint refuses everything: an
// unauthenticated path that mutates the catalogue is not something to leave
// open by default.
func (s *Server) HandleImporterWebhook(w http.ResponseWriter, r *http.Request) {
	want := strings.TrimSpace(os.Getenv("WEBHOOK_TOKEN"))
	if want == "" {
		http.Error(w, "webhook disabled: WEBHOOK_TOKEN is not set", http.StatusForbidden)
		return
	}
	got := strings.TrimSpace(r.Header.Get("X-Webhook-Token"))
	if got == "" {
		got = strings.TrimSpace(r.URL.Query().Get("token"))
	}
	if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	var payload map[string]any
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}

	event, _ := payload["eventType"].(string)
	if event == "" {
		event, _ = payload["EventType"].(string)
	}

	// The connection cannot be saved in the importer's UI unless its Test
	// button succeeds, and a test payload carries no paths.
	if strings.EqualFold(event, "Test") {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "event": event, "message": "webhook reachable"})
		return
	}

	var paths []string
	collectWebhookPaths(payload, &paths)
	if len(paths) == 0 {
		// Author-level and health events carry no file paths. Accepting them
		// quietly keeps the importer's log clean; failing would make every
		// such event look like a broken integration.
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true, "event": event, "indexed": 0, "message": "no book file paths in payload",
		})
		return
	}
	if len(paths) > scanner.MaxIndexPaths {
		http.Error(w, fmt.Sprintf("payload names %d files, limit is %d", len(paths), scanner.MaxIndexPaths),
			http.StatusRequestEntityTooLarge)
		return
	}
	curate := curationEnabled() && curatesEvent(event)
	log.Printf("[webhook] %s: %d path(s) reported, curate=%t", event, len(paths), curate)
	s.indexPathsOrConflict(w, paths, true, curate)
}

// liftTokenFromQuery moves a ?token= query parameter into the X-Webhook-Token
// header and strips it from the URL, so the access log never records it.
//
// An importer's Webhook connection offers no custom headers, so the token has
// to travel in the URL -- which the request logger would otherwise write out
// in full on every import. The webhook handler reads the header, so it is
// unaffected; a header the caller set explicitly wins. Scoped to the webhook
// route, so no other handler's query string is rewritten.
func liftTokenFromQuery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != importerWebhookPath {
			next.ServeHTTP(w, r)
			return
		}
		q := r.URL.Query()
		if q.Has("token") {
			if strings.TrimSpace(r.Header.Get("X-Webhook-Token")) == "" {
				r.Header.Set("X-Webhook-Token", q.Get("token"))
			}
			q.Del("token")
			r.URL.RawQuery = q.Encode()
			r.RequestURI = r.URL.RequestURI()
		}
		next.ServeHTTP(w, r)
	})
}
