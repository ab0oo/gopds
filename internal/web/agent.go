// SPDX-License-Identifier: MIT

package web

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ab0oo/gopds/internal/database"
	"github.com/ab0oo/gopds/internal/scanner"
	"github.com/go-chi/chi/v5"
)

// HandleBookProposals returns the upstream suggestions stored for one book,
// alongside what the file currently says, so a caller can decide per field
// without re-running an enrichment pass.
func (s *Server) HandleBookProposals(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	book, err := s.db.GetBookByID(id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "Book not found", http.StatusNotFound)
			return
		}
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	pendingOnly := !strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("include_applied")), "true")
	props, err := s.db.GetProposals(book.ID, pendingOnly)
	if err != nil {
		log.Printf("proposals for book %d: %v", book.ID, err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	var live *scanner.EPUBMetadata
	if p, perr := s.resolveBookPath(book); perr == nil {
		live = liveMetadataOf(p)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		BookID    int                   `json:"book_id"`
		Count     int                   `json:"count"`
		Proposals []database.Proposal   `json:"proposals"`
		Live      *scanner.EPUBMetadata `json:"live"`
	}{BookID: book.ID, Count: len(props), Proposals: props, Live: live})
}

// HandlePendingProposals lists outstanding suggestions across the library.
func (s *Server) HandlePendingProposals(w http.ResponseWriter, r *http.Request) {
	limit := parseIntDefault(r.URL.Query().Get("limit"), 200)
	if limit < 1 {
		limit = 200
	}
	if limit > 2000 {
		limit = 2000
	}
	offset := parseIntDefault(r.URL.Query().Get("offset"), 0)

	props, err := s.db.GetPendingProposals(r.URL.Query().Get("field"),
		r.URL.Query().Get("confidence"), limit, offset)
	if err != nil {
		log.Printf("pending proposals: %v", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	byField, total, err := s.db.CountPendingProposals()
	if err != nil {
		log.Printf("counting proposals: %v", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Count        int                 `json:"count"`
		PendingTotal int                 `json:"pending_total"`
		ByField      map[string]int      `json:"pending_by_field"`
		Proposals    []database.Proposal `json:"proposals"`
	}{Count: len(props), PendingTotal: total, ByField: byField, Proposals: props})
}

// proposalSelector names proposals to write. An empty Fields list means every
// pending field for that book.
type proposalSelector struct {
	BookID int      `json:"book_id"`
	Fields []string `json:"fields"`
}

type enrichApplyRequest struct {
	Apply []proposalSelector `json:"apply"`
	// Confidence and Field filter a bulk apply when Apply is empty.
	Confidence string `json:"confidence"`
	Field      string `json:"field"`
	Limit      int    `json:"limit"`
	DryRun     bool   `json:"dry_run"`
}

type enrichApplyResult struct {
	BookID int    `json:"book_id"`
	Title  string `json:"title"`
	// Written names the fields actually committed to the file. A dry run
	// fills WouldWrite instead, so the two can never be confused.
	Written    []string          `json:"written"`
	WouldWrite []string          `json:"would_write,omitempty"`
	Report     map[string]string `json:"report,omitempty"`
	Error      string            `json:"error,omitempty"`
}

// HandleEnrichApply writes stored proposals into the EPUB files.
//
// The automated enrichment pass only ever persisted the description, so every
// other field it fetched -- identifier, publisher, date, language, subjects --
// was proposed and thrown away. This is the endpoint that can actually act on
// them, either for an explicit list of (book, field) pairs or filtered in bulk,
// and it fills gaps only: a field with a local value is never overwritten.
func (s *Server) HandleEnrichApply(w http.ResponseWriter, r *http.Request) {
	var req enrichApplyRequest
	if r.ContentLength > 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid JSON body", http.StatusBadRequest)
			return
		}
	}
	if req.Limit <= 0 {
		req.Limit = 200
	}

	selectors := req.Apply
	if len(selectors) == 0 {
		props, err := s.db.GetPendingProposals(req.Field, req.Confidence, req.Limit*len(metadataFields), 0)
		if err != nil {
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		byBook := map[int][]string{}
		order := []int{}
		for _, p := range props {
			if _, seen := byBook[p.BookID]; !seen {
				order = append(order, p.BookID)
			}
			byBook[p.BookID] = append(byBook[p.BookID], p.Field)
		}
		for _, id := range order {
			if len(selectors) >= req.Limit {
				break
			}
			selectors = append(selectors, proposalSelector{BookID: id, Fields: byBook[id]})
		}
	}

	results := make([]enrichApplyResult, 0, len(selectors))
	written := 0
	for _, sel := range selectors {
		res := s.applyProposalsToBook(sel, req.DryRun)
		if len(res.Written) > 0 {
			written++
		}
		results = append(results, res)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		DryRun  bool                `json:"dry_run"`
		Books   int                 `json:"books"`
		Changed int                 `json:"books_changed"`
		Results []enrichApplyResult `json:"results"`
	}{DryRun: req.DryRun, Books: len(selectors), Changed: written, Results: results})
}

func (s *Server) applyProposalsToBook(sel proposalSelector, dryRun bool) enrichApplyResult {
	out := enrichApplyResult{BookID: sel.BookID, Written: []string{}}

	book, err := s.db.GetBookByID(fmt.Sprint(sel.BookID))
	if err != nil {
		out.Error = "book not found"
		return out
	}
	out.Title = book.Title

	bookPath, err := s.resolveBookPath(book)
	if err != nil {
		out.Error = "book file not found"
		return out
	}

	props, err := s.db.GetProposals(sel.BookID, true)
	if err != nil {
		out.Error = "could not read proposals"
		return out
	}
	if len(props) == 0 {
		out.Error = "no pending proposals"
		return out
	}

	wanted := map[string]bool{}
	for _, f := range sel.Fields {
		wanted[strings.ToLower(strings.TrimSpace(f))] = true
	}

	live := liveMetadataOf(bookPath)
	want := scanner.MetadataUpdate{
		Title:       live.Title,
		Creator:     live.Author,
		Language:    live.Language,
		Identifier:  live.Identifier,
		Publisher:   live.Publisher,
		Date:        live.Date,
		Description: live.Description,
		// Subjects only if a proposal below supplies them. Handing back the
		// list read from the file prunes what the read deduped.
		Series:      live.Series,
		SeriesIndex: live.SeriesIndex,
	}
	if len(live.Authors) > 1 {
		want.Creators = live.Authors
	}
	if len(live.Identifiers) > 1 {
		want.Identifiers = live.Identifiers
	}

	out.Report = map[string]string{}
	applied := []string{}
	for _, p := range props {
		if len(wanted) > 0 && !wanted[strings.ToLower(p.Field)] {
			continue
		}
		newVal := strings.TrimSpace(p.New)
		if newVal == "" {
			continue
		}
		// Gaps only: a local value always outranks a remote guess.
		switch p.Field {
		case "description":
			if strings.TrimSpace(live.Description) != "" {
				out.Report[p.Field] = "skipped: already set"
				continue
			}
			want.Description = newVal
		case "publisher":
			if strings.TrimSpace(live.Publisher) != "" {
				out.Report[p.Field] = "skipped: already set"
				continue
			}
			want.Publisher = newVal
		case "date":
			if strings.TrimSpace(live.Date) != "" {
				out.Report[p.Field] = "skipped: already set"
				continue
			}
			want.Date = newVal
		case "language":
			if strings.TrimSpace(live.Language) != "" {
				out.Report[p.Field] = "skipped: already set"
				continue
			}
			want.Language = newVal
		case "identifier":
			if strings.TrimSpace(live.Identifier) != "" {
				out.Report[p.Field] = "skipped: already set"
				continue
			}
			want.Identifier = newVal
		case "subjects":
			if len(live.Subjects) > 0 {
				out.Report[p.Field] = "skipped: already set"
				continue
			}
			parts := strings.Split(newVal, ",")
			subs := make([]string, 0, len(parts))
			for _, v := range parts {
				if v = strings.TrimSpace(v); v != "" {
					subs = append(subs, v)
				}
			}
			if len(subs) == 0 {
				continue
			}
			want.Subjects = subs
		default:
			out.Report[p.Field] = "skipped: field not writable"
			continue
		}
		applied = append(applied, p.Field)
		// Said in the past tense only when it happened. A dry run that
		// reports "applied" and writes nothing is the same lie the cover
		// filler used to tell, and it is the kind this project can least
		// afford.
		if dryRun {
			out.Report[p.Field] = "would apply"
		} else {
			out.Report[p.Field] = "applied"
		}
	}

	if len(applied) == 0 {
		if out.Error == "" {
			out.Error = "nothing to fill"
		}
		return out
	}

	intent, err := resolveMetadataIntent(book.ID, live, want, dryRun)
	if err != nil {
		out.Error = err.Error()
		return out
	}
	if dryRun {
		out.WouldWrite = applied
		return out
	}
	if _, err := s.commitMetadata(book, bookPath, intent); err != nil {
		out.Error = err.Error()
		return out
	}
	if err := s.db.MarkProposalsApplied(book.ID, applied, time.Now().UTC()); err != nil {
		log.Printf("marking proposals applied for book %d: %v", book.ID, err)
	}
	out.Written = applied
	return out
}

// capabilityEndpoint describes one route in terms a caller cares about: what
// it changes, and whether it can be previewed.
type capabilityEndpoint struct {
	Method   string   `json:"method"`
	Path     string   `json:"path"`
	Writes   []string `json:"writes"`
	DryRun   bool     `json:"supports_dry_run"`
	Notes    string   `json:"notes,omitempty"`
	BulkSafe bool     `json:"bulk"`
}

// HandleCapabilities describes what each admin endpoint actually modifies.
//
// Which endpoints touch EPUB files, which only touch the cache, and which only
// touch the database was previously discoverable just by reading the source.
// This states it, so a caller can plan a run instead of inferring one.
func (s *Server) HandleCapabilities(w http.ResponseWriter, r *http.Request) {
	eps := []capabilityEndpoint{
		{Method: "POST", Path: "/api/admin/enrich", Writes: []string{"db:enrich_proposals", "db:books.description"},
			DryRun: true, BulkSafe: true,
			Notes: "Looks books up upstream and stores proposals. Never writes EPUB files. ?limit= &offset= &retry_after_hours= page the queue; ?apply=true persists the description."},
		{Method: "GET", Path: "/api/admin/enrich/proposals", Writes: nil, Notes: "Proposals from the current or last run, in memory."},
		{Method: "GET", Path: "/api/admin/proposals", Writes: nil, Notes: "Stored pending proposals library-wide. Survives restarts."},
		{Method: "GET", Path: "/api/books/{id}/proposals", Writes: nil, Notes: "Stored proposals for one book, plus what the file says now."},
		{Method: "POST", Path: "/api/admin/enrich/apply", Writes: []string{"epub:metadata", "db:books"},
			DryRun: true, BulkSafe: true,
			Notes: "Writes stored proposals into EPUB files. Fills gaps only; never overwrites a local value."},
		{Method: "POST", Path: "/api/admin/covers/upgrade", Writes: []string{"cache:data/covers"},
			DryRun: true, BulkSafe: true,
			Notes: "Finds better artwork online and writes the cover cache. Does NOT write EPUB files; use PUT /api/books/{id}/cover with write_to_epub for that."},
		{Method: "PUT", Path: "/api/books/{id}/cover", Writes: []string{"cache:data/covers", "epub:cover", "file:cover.jpg"},
			DryRun: true,
			Notes:  "write_to_epub also drops a sibling cover.jpg next to the book. File permissions are preserved across the rewrite."},
		{Method: "PUT", Path: "/api/books/{id}/metadata", Writes: []string{"epub:metadata", "db:books"},
			DryRun: true,
			Notes:  "Full replace: omitted fields are cleared. Prefer PATCH. Accepts authors[]/identifiers[] to keep repeated fields."},
		{Method: "PATCH", Path: "/api/books/{id}/metadata", Writes: []string{"epub:metadata", "db:books"},
			DryRun: true,
			Notes:  "Partial update: only the fields present in the body change. Repeated fields round-trip, so co-authors survive."},
		{Method: "POST", Path: "/api/admin/rescan", Writes: []string{"db:books", "db:book_enrichment"},
			BulkSafe: true,
			Notes: "Incremental by file mod time. A metadata write advances mod_time, so use ?force=true to re-read and rescore every book without clearing the cover cache. " +
				"NEITHER form removes rows for books whose files are gone -- only POST /api/admin/rebuild prunes, and it clears the cover cache as well. " +
				"Delete files and rescan and the catalogue still lists them. " +
				"A book that MOVED is matched back to its existing row and keeps its id, so long as the match is unambiguous."},
		{Method: "POST", Path: "/api/admin/index", Writes: []string{"db:books", "db:book_enrichment", "cache:data/covers"},
			BulkSafe: true,
			Notes:    "Re-reads named books instead of walking the library: {\"paths\":[...]}. Forces by default, since a rename leaves mod_time untouched. Paths from another application's mount point are resolved against this library. A path whose file is gone removes its row; a rename reported as old+new keeps the book's id. 409s while a library scan holds the database writer. At most " + strconv.Itoa(scanner.MaxIndexPaths) + " paths per call."},
		{Method: "POST", Path: "/api/admin/covers/fill", Writes: []string{"cache:data/covers"},
			BulkSafe: true,
			Notes:    "Extracts artwork for books that have no cached cover, leaving every existing cached cover alone. Writes only the derived cache, never a book, so it cannot damage the library. The cache lives beside the database: an install moved or restored with only the .db file serves a full catalogue with almost no artwork, and this refills it without re-reading every book. Runs for real by default -- there is nothing to preview."},
		{Method: "GET", Path: "/api/admin/covers/cache", Writes: nil,
			Notes: "How complete the cover cache is: books, cached, missing."},
		{Method: "POST", Path: "/api/admin/restore-metadata", Writes: []string{"epub:metadata"},
			DryRun: true,
			Notes:  "Puts back Dublin Core elements and attributes that releases up to v0.1.0 deleted, taking them from a reference copy of each book. Requires METADATA_REFERENCE_ROOT and refuses everything while that is unset -- the lost values are not in the file, and not in this database either, which only ever stored the first element of each field. Only ADDS: a normalised title, canonicalised author or enriched description is intended work and is left alone, because restoration is keyed on an element count that fell rather than on a value having changed. dry_run defaults to TRUE. Idempotent, and subject to the same no-regression guard as any other write. 409s during a library scan."},
		{Method: "POST", Path: "/api/admin/webhook/importer", Writes: []string{"db:books", "db:book_enrichment", "db:enrich_proposals", "cache:data/covers", "epub:metadata", "epub:cover", "file:cover.jpg"},
			BulkSafe: true,
			Notes:    "Webhook endpoint for an external importer (Readarr, Chaptarr). Authenticated by WEBHOOK_TOKEN via X-Webhook-Token or ?token=, not a session; refuses everything when that is unset. Extracts book-file paths from the payload and indexes them like /api/admin/index. Import and upgrade events also queue background curation (unless WEBHOOK_CURATE=off): an exact upstream match fills empty metadata fields in the EPUB, held for review on a language mismatch without an agreeing ISBN; a cover flagged missing/thin/bad is replaced from an ISBN lookup. Locked books are skipped. Queued ids are returned as curation_queued."},
		{Method: "GET", Path: "/api/admin/repair", Writes: nil,
			Notes: "Read-only. What the startup check found: EPUBs carrying damage from releases up to v0.1.0 (mimetype extra fields, cover pages broken by the old cover writer). Nothing is changed until /api/admin/repair/apply."},
		{Method: "POST", Path: "/api/admin/repair/check", Writes: nil,
			Notes: "Re-runs the read-only damage check in the background."},
		{Method: "POST", Path: "/api/admin/repair/apply", Writes: []string{"epub:mimetype", "epub:opf", "epub:xhtml"},
			Notes: "Requires {\"confirm\": true}; optional \"paths\" relative to BOOK_PATH. Undoes only damage the old releases caused, copying everything else verbatim. Refused while a library scan runs. Back up first."},
		{Method: "POST", Path: "/api/admin/rebuild", Writes: []string{"db:books", "db:book_enrichment", "cache:data/covers"},
			BulkSafe: true,
			Notes:    "Re-reads every book and clears the cover cache. Book ids are preserved."},
		{Method: "GET", Path: "/api/books/{id}/series/lookup", Writes: nil,
			Notes: "Series proposals for one book, from Wikidata (both link directions, plus the volume " +
				"list in its Wikipedia article), the books' own filenames, the series already recorded, " +
				"and -- with ?author_shelf=true, or when nothing else was found -- every book by the " +
				"author, unnumbered, for a series no source knows. Writes nothing."},
		{Method: "GET", Path: "/api/admin/series/from-names", Writes: nil,
			Notes: "Every series the library's own filenames imply, grouped and ordered, for review. " +
				"Writes nothing; apply a shelf with POST /api/admin/series/apply."},
		{Method: "GET", Path: "/api/admin/quality", Writes: nil, Notes: "Library-wide scores and flag counts."},
		{Method: "GET", Path: "/api/admin/quality/queue", Writes: nil, Notes: "Worst-scoring books first; ?limit= &offset= page it."},
	}

	byField, pendingTotal, err := s.db.CountPendingProposals()
	if err != nil {
		log.Printf("capabilities: counting proposals: %v", err)
		byField = map[string]int{}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Library struct {
			BookPath string `json:"book_path"`
			DBPath   string `json:"db_path"`
			CoverDir string `json:"cover_cache"`
		} `json:"library"`
		WriteTargets    map[string]string    `json:"write_targets"`
		MetadataFields  []string             `json:"metadata_fields"`
		Endpoints       []capabilityEndpoint `json:"endpoints"`
		PendingTotal    int                  `json:"pending_proposals_total"`
		PendingByField  map[string]int       `json:"pending_proposals_by_field"`
		GoogleBooks     string               `json:"google_books_notice"`
		RateLimits      []rateNotice         `json:"rate_limits"`
		EnrichRateMS    string               `json:"enrich_rate_ms"`
		CategorySource  string               `json:"category_source"`
		PermissionsNote string               `json:"permissions_note"`
	}{
		Library: struct {
			BookPath string `json:"book_path"`
			DBPath   string `json:"db_path"`
			CoverDir string `json:"cover_cache"`
		}{
			BookPath: libraryRootPath(),
			DBPath:   strings.TrimSpace(os.Getenv("DB_PATH")),
			CoverDir: "./data/covers",
		},
		WriteTargets: map[string]string{
			"epub:metadata":        "rewrites the book's OPF inside the EPUB (atomic: temp file + rename, original mode preserved)",
			"epub:cover":           "rewrites the EPUB with a canonical cover.jpg",
			"file:cover.jpg":       "writes a sibling cover.jpg next to the EPUB",
			"cache:data/covers":    "server-side cover cache only; the EPUB is untouched",
			"db:books":             "the catalogue row",
			"db:book_enrichment":   "quality score, review flags, attempt stamp",
			"db:enrich_proposals":  "stored upstream suggestions",
			"db:books.description": "catalogue description only",
		},
		MetadataFields:  metadataFields,
		Endpoints:       eps,
		PendingTotal:    pendingTotal,
		PendingByField:  byField,
		GoogleBooks:     googleBooks.Notice(),
		RateLimits:      rateNotices(),
		EnrichRateMS:    strings.TrimSpace(os.Getenv("ENRICH_RATE_MS")),
		CategorySource:  strings.TrimSpace(os.Getenv("CATEGORY_SOURCE")),
		PermissionsNote: "EPUB rewrites preserve the file's permission bits but the file becomes owned by the server's uid; mount the library writable by that uid.",
	})
}

// HandleRateLimits reports which upstreams are currently refusing us and for
// how long. Without this a caller cannot tell a quiet library from a throttled
// one, and neither could the UI.
func (s *Server) HandleRateLimits(w http.ResponseWriter, r *http.Request) {
	notices := rateNotices()
	w.Header().Set("Content-Type", "application/json")
	if len(notices) > 0 {
		// Advertise the soonest resume so a polling client can wait it out.
		soonest := notices[0].RetryAfterS
		for _, n := range notices[1:] {
			if n.RetryAfterS < soonest {
				soonest = n.RetryAfterS
			}
		}
		w.Header().Set("Retry-After", strconv.Itoa(soonest))
	}
	_ = json.NewEncoder(w).Encode(struct {
		Limited bool         `json:"limited"`
		Notice  string       `json:"notice,omitempty"`
		Sources []rateNotice `json:"sources"`
	}{Limited: len(notices) > 0, Notice: rateNoticeText(), Sources: notices})
}
