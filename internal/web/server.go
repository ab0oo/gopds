// SPDX-License-Identifier: MIT

package web

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"image"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/ab0oo/gopds/internal/database"
	"github.com/ab0oo/gopds/internal/normalize"
	"github.com/ab0oo/gopds/internal/scanner"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

type Server struct {
	db   *database.DB
	uiFS embed.FS

	rebuildMu    sync.Mutex
	rebuildState rebuildStatus

	adminUser string
	adminPass string

	sessionMu sync.Mutex
	sessions  map[string]authSession

	enrichOnce sync.Once
	enricher   *enricher

	// Webhook curation: a queue drained by one worker, and seams for tests.
	curateOnce sync.Once
	curateQ    *curateQueue
	curate     *curateHooks

	// dbWriteMu serialises the short write bursts of webhook indexing and
	// curation, which otherwise contend for SQLite's single writer.
	dbWriteMu sync.Mutex

	// repair holds the read-only damage check and any repair an admin runs.
	repair repairState

	emailOnce sync.Once
	email     *emailState
}

type authSession struct {
	Username  string
	ExpiresAt time.Time
}

type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type authStatusPayload struct {
	Authenticated bool   `json:"authenticated"`
	Username      string `json:"username,omitempty"`
}

const (
	sessionCookieName = "gopds_session"
	sessionTTL        = 12 * time.Hour
)

type rebuildStatus struct {
	Running     bool      `json:"running"`
	Operation   string    `json:"operation"`
	Phase       string    `json:"phase"`
	Message     string    `json:"message"`
	StartedAt   time.Time `json:"started_at,omitempty"`
	CompletedAt time.Time `json:"completed_at,omitempty"`
	Count       int       `json:"count"`
	Error       string    `json:"error,omitempty"`
}

// metadataRequest is the body of a PUT.
//
// Every field is a pointer so that ABSENT and EMPTY are different things. They
// used to be the same: a value type decodes a missing key and an explicit ""
// identically, so the handler could not tell "clear the publisher" from "I did
// not mention the publisher". A caller sending only title, author and series
// therefore wiped dc:description, dc:language, dc:date and dc:publisher, and
// the write guard allowed it because every one of those fields looked
// deliberately emptied.
//
// With pointers the rule is uniform across PUT and PATCH: a field that is not
// sent is left exactly as it is. Sending a field as "" still clears it, which
// is what the editor does when you empty a box, so clearing remains possible
// and is now always deliberate.
type metadataRequest struct {
	Title  *string `json:"title"`
	Author *string `json:"author"`
	// Authors, when present, is the authoritative contributor list and wins
	// over Author, so a co-authored book can be edited without flattening it.
	Authors    *[]string `json:"authors"`
	Language   *string   `json:"language"`
	Identifier *string   `json:"identifier"`
	// Identifiers, when present, is the authoritative list and wins over
	// Identifier.
	Identifiers *[]string `json:"identifiers"`
	Publisher   *string   `json:"publisher"`
	Date        *string   `json:"date"`
	Description *string   `json:"description"`
	Subjects    *[]string `json:"subjects"`
	Series      *string   `json:"series"`
	SeriesIndex *string   `json:"series_index"`
	// DryRun resolves and reports the write without touching the file.
	DryRun bool `json:"dry_run"`
}

// sentOr returns the caller's value when the field was present, and the
// fallback when it was not.
func sentOr(sent *string, fallback string) string {
	if sent == nil {
		return fallback
	}
	return strings.TrimSpace(*sent)
}

// sentListOr is sentOr for repeated fields.
func sentListOr(sent *[]string, fallback []string) []string {
	if sent == nil {
		return fallback
	}
	return trimAll(*sent)
}

// sentList returns the list only if the caller sent one. For dc:creator and
// dc:identifier that is the right default: a nil list routes the write through
// the single-value path, which edits the primary element and leaves every
// other one untouched. Nothing is lost by it -- an unmentioned element is no
// longer removable by any path.
// applyPrimaryIdentifierEdit names the element a single-field identifier edit
// should land on, so it changes the one that held the old value rather than
// whichever happens to be first. 2,008 books in a 3,839-book library declare
// more than one dc:identifier.
//
// It used to rebuild the whole list from live.Identifiers and hand that to the
// writer. That list is DEDUPED -- reading collapses equal values -- so on a
// book whose elements repeat a value it was shorter than the element count and
// the write pruned one. 640 books are in that state, 16.7% of the library, and
// every single-field identifier edit on them was refused. Naming the old value
// instead cannot change the count.
func applyPrimaryIdentifierEdit(want *scanner.MetadataUpdate, live *scanner.EPUBMetadata, sentSingle, sentList bool) {
	if sentList || !sentSingle || len(live.Identifiers) < 2 {
		return
	}
	if strings.TrimSpace(want.Identifier) == strings.TrimSpace(live.Identifier) {
		return
	}
	want.ReplaceIdentifierValue = strings.TrimSpace(live.Identifier)
}

// identifierAlreadyPresent reports why a single-field identifier edit cannot be
// carried out, when the value asked for is already on the book under another
// scheme. Writing it would leave two elements holding one value and destroy
// the other -- so the request is refused with the reason rather than with a
// generic failure the caller cannot act on.
func identifierAlreadyPresent(live *scanner.EPUBMetadata, want scanner.MetadataUpdate, sentSingle, sentList bool) string {
	if sentList || !sentSingle || want.ReplaceIdentifierValue == "" {
		return ""
	}
	target := strings.TrimSpace(want.Identifier)
	for _, existing := range live.Identifiers {
		if strings.TrimSpace(existing) == target && target != want.ReplaceIdentifierValue {
			return "identifier " + target + " is already on this book under another scheme; " +
				"edit that element instead, or send the whole identifiers list to say what the set should be"
		}
	}
	return ""
}

func sentList(sent *[]string) []string {
	if sent == nil {
		return nil
	}
	return trimAll(*sent)
}

// declaredRemovals names the fields a request authorises the writer to take
// elements away from, and how many values it expects to be left.
//
// Only two kinds of field qualify: one sent as "" (the caller is emptying it,
// floor 0) and a repeated field sent as a list (the caller is replacing the
// whole set, floor len). A field sent with ordinary text removes nothing, so
// it is left out and keeps the guard's full no-loss protection; a field not
// sent at all is not the caller's business and is likewise absent.
//
// The old version of this inferred the list from which fields arrived empty,
// and that inference was the bug: on a partial request everything unmentioned
// looked deliberately cleared, so the guard stood down exactly where it was
// needed and four fields were destroyed on real books.
func declaredRemovals(singles map[string]*string, lists map[string]*[]string) map[string]int {
	declared := map[string]int{}
	for tag, sent := range singles {
		if sent != nil && strings.TrimSpace(*sent) == "" {
			declared[tag] = 0
		}
	}
	for tag, sent := range lists {
		if sent != nil {
			declared[tag] = len(trimAll(*sent))
		}
	}
	return declared
}

func (r metadataRequest) declaredRemovals() map[string]int {
	return declaredRemovals(
		map[string]*string{
			"title":       r.Title,
			"language":    r.Language,
			"publisher":   r.Publisher,
			"date":        r.Date,
			"description": r.Description,
			// Not a Dublin Core element, but it obeys the same rule: an
			// explicit "" removes the EPUB 3 collection, an absent field
			// leaves it alone.
			"series": r.Series,
		},
		map[string]*[]string{
			"subject":    r.Subjects,
			"creator":    r.Authors,
			"identifier": r.Identifiers,
		},
	)
}

// The patch request answers the same question, so both verbs obey one rule:
// what you send is what may change.
func (r metadataPatchRequest) declaredRemovals() map[string]int {
	return declaredRemovals(
		map[string]*string{
			"title":       r.Title,
			"language":    r.Language,
			"publisher":   r.Publisher,
			"date":        r.Date,
			"description": r.Description,
			// Not a Dublin Core element, but it obeys the same rule: an
			// explicit "" removes the EPUB 3 collection, an absent field
			// leaves it alone.
			"series": r.Series,
		},
		map[string]*[]string{
			"subject":    r.Subjects,
			"creator":    r.Authors,
			"identifier": r.Identifiers,
		},
	)
}

// metadataPatchRequest addresses individual fields. A nil pointer means "leave
// this alone". Both verbs decode that way now; PATCH keeps its own type
// because it reports what changed and reads the rest of the record back from
// the file.
type metadataPatchRequest struct {
	Title       *string   `json:"title"`
	Author      *string   `json:"author"`
	Authors     *[]string `json:"authors"`
	Language    *string   `json:"language"`
	Identifier  *string   `json:"identifier"`
	Identifiers *[]string `json:"identifiers"`
	Publisher   *string   `json:"publisher"`
	Date        *string   `json:"date"`
	Description *string   `json:"description"`
	Subjects    *[]string `json:"subjects"`
	Series      *string   `json:"series"`
	SeriesIndex *string   `json:"series_index"`
	DryRun      bool      `json:"dry_run"`
}

type metadataCandidate struct {
	Source string `json:"source"`
	Title  string `json:"title"`
	// Author is the first contributor, kept for callers that only want one.
	Author string `json:"author"`
	// Authors is every contributor the source named, in its order.
	//
	// Both upstreams answer with a list and this used to keep element zero
	// and discard the rest without a word: OpenLibrary returns
	// ["Arthur C. Clarke", "Frederik Pohl"] for The Last Theorem, and the
	// screen showed one author as though that were the answer. 588 books in
	// a 3,836-book library have co-authors to lose this way.
	Authors     []string `json:"authors"`
	Language    string   `json:"language"`
	Identifier  string   `json:"identifier"`
	Publisher   string   `json:"publisher"`
	Date        string   `json:"date"`
	Description string   `json:"description"`
	Subjects    []string `json:"subjects"`
	Series      string   `json:"series"`
	SeriesIndex string   `json:"series_index"`
	Key         string   `json:"key"`
}

type metadataSearchPayload struct {
	NumFound int                 `json:"num_found"`
	Query    string              `json:"query"`
	Results  []metadataCandidate `json:"results"`
	Notice   string              `json:"notice,omitempty"`
}

type coverCandidate struct {
	Key        string `json:"key"`
	Name       string `json:"name"`
	MediaType  string `json:"media_type"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
	IsCurrent  bool   `json:"is_current"`
	Declared   bool   `json:"declared"`
	PreviewURL string `json:"preview_url"`
	Source     string `json:"source"`
	Remote     bool   `json:"remote"`
	ImageURL   string `json:"image_url,omitempty"`
}

type updateCoverRequest struct {
	Key         string `json:"key"`
	WriteToEPUB bool   `json:"write_to_epub"`
	ImageURL    string `json:"image_url,omitempty"`
	// DryRun resolves the candidate and reports what would change without
	// writing the cache, the EPUB or the sibling cover.jpg.
	DryRun bool `json:"dry_run"`
}

type openLibrarySearchResponse struct {
	NumFound int `json:"numFound"`
	Docs     []struct {
		Key              string   `json:"key"`
		Title            string   `json:"title"`
		AuthorName       []string `json:"author_name"`
		Language         []string `json:"language"`
		ISBN             []string `json:"isbn"`
		CoverI           int      `json:"cover_i"`
		Publisher        []string `json:"publisher"`
		FirstPublishYear int      `json:"first_publish_year"`
		Subject          []string `json:"subject"`
	} `json:"docs"`
}

type openLibraryEditionResponse struct {
	Key         string   `json:"key"`
	Title       string   `json:"title"`
	PublishDate string   `json:"publish_date"`
	Publishers  []string `json:"publishers"`
	ISBN10      []string `json:"isbn_10"`
	ISBN13      []string `json:"isbn_13"`
	Subjects    []string `json:"subjects"`
	ByStatement string   `json:"by_statement"`
	Description flexText `json:"description"`
	Works       []struct {
		Key string `json:"key"`
	} `json:"works"`
	Languages []openLibraryKeyRef `json:"languages"`
}

type openLibraryKeyRef struct {
	Key string `json:"key"`
}

type openLibraryWorkResponse struct {
	Key         string   `json:"key"`
	Title       string   `json:"title"`
	Description flexText `json:"description"`
	Subjects    []string `json:"subjects"`
}

type googleBooksResponse struct {
	Items []struct {
		ID         string `json:"id"`
		VolumeInfo struct {
			Title               string   `json:"title"`
			Authors             []string `json:"authors"`
			Publisher           string   `json:"publisher"`
			PublishedDate       string   `json:"publishedDate"`
			Description         string   `json:"description"`
			Language            string   `json:"language"`
			Categories          []string `json:"categories"`
			IndustryIdentifiers []struct {
				Type       string `json:"type"`
				Identifier string `json:"identifier"`
			} `json:"industryIdentifiers"`
			ImageLinks struct {
				SmallThumbnail string `json:"smallThumbnail"`
				Thumbnail      string `json:"thumbnail"`
				Small          string `json:"small"`
				Medium         string `json:"medium"`
				Large          string `json:"large"`
				ExtraLarge     string `json:"extraLarge"`
			} `json:"imageLinks"`
		} `json:"volumeInfo"`
	} `json:"items"`
}

type flexText struct {
	Value string
}

func (f *flexText) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		f.Value = strings.TrimSpace(s)
		return nil
	}
	var obj struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(data, &obj); err == nil {
		f.Value = strings.TrimSpace(obj.Value)
		return nil
	}
	f.Value = ""
	return nil
}

func NewServer(db *database.DB, uiFS embed.FS) *Server {
	adminUser := strings.TrimSpace(os.Getenv("ADMIN_USERNAME"))
	if adminUser == "" {
		adminUser = "admin"
	}
	adminPass := os.Getenv("ADMIN_PASSWORD")
	if strings.TrimSpace(adminPass) == "" {
		log.Printf("warning: ADMIN_PASSWORD is empty; authenticated features are disabled until it is set")
	}

	s := &Server{
		db:        db,
		uiFS:      uiFS,
		adminUser: adminUser,
		adminPass: adminPass,
		sessions:  make(map[string]authSession),
	}
	s.emailState() // report SMTP configuration problems at startup
	return s
}

func (s *Server) Router() http.Handler {
	r := chi.NewRouter()
	// Ahead of the logger, which prints the request URI verbatim.
	r.Use(liftTokenFromQuery)
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)

	publicFS, err := fs.Sub(s.uiFS, "web/ui")
	if err != nil {
		log.Fatalf("FS Sub Error: %v", err)
	}

	r.Get("/opds", s.HandleCatalog)
	r.Get("/opds/authors", s.HandleAuthorsCatalog)
	r.Get("/opds/series", s.HandleSeriesCatalog)
	r.Get("/opds/categories", s.HandleCategoriesCatalog)
	r.Get("/", s.HandleRoot)
	r.Get("/favicon.ico", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	r.Get("/api/auth/status", s.HandleAuthStatus)
	r.Post("/api/auth/login", s.HandleAuthLogin)
	r.Post("/api/auth/logout", s.HandleAuthLogout)
	r.Get("/api/books", s.HandleBooksJSON)
	r.Get("/api/books/{id}/metadata/live", s.requireAuth(s.HandleLiveMetadata))
	r.Put("/api/books/{id}/metadata", s.requireAuth(s.HandleUpdateMetadata))
	r.Patch("/api/books/{id}/metadata", s.requireAuth(s.HandlePatchMetadata))
	r.Get("/api/books/{id}/proposals", s.requireAuth(s.HandleBookProposals))
	r.Get("/api/books/{id}/covers/candidates", s.requireAuth(s.HandleCoverCandidates))
	r.Get("/api/books/{id}/covers/online", s.requireAuth(s.HandleOnlineCoverCandidates))
	r.Get("/api/books/{id}/covers/candidates/{key}", s.requireAuth(s.HandleCoverCandidateImage))
	r.Put("/api/books/{id}/cover", s.requireAuth(s.HandleUpdateCover))
	r.Get("/api/books/{id}/series/lookup", s.requireAuth(s.HandleSeriesLookup))
	r.Post("/api/admin/series/apply", s.requireAuth(s.HandleSeriesApply))
	r.Get("/api/admin/series/from-names", s.requireAuth(s.HandleSeriesFromNames))
	r.Get("/api/books/{id}/series/cleanup", s.requireAuth(s.HandleSeriesCleanup))
	r.Post("/api/admin/series/cleanup/apply", s.requireAuth(s.HandleSeriesCleanupApply))
	r.Post("/api/admin/rebuild", s.requireAuth(s.HandleRebuildLibrary))
	r.Post("/api/admin/rescan", s.requireAuth(s.HandleRescanLibrary))
	r.Post("/api/admin/index", s.requireAuth(s.HandleIndexPaths))
	r.Post("/api/admin/restore-metadata", s.requireAuth(s.HandleRestoreMetadata))
	r.Post("/api/admin/covers/fill", s.requireAuth(s.HandleFillCovers))
	r.Get("/api/admin/covers/cache", s.requireAuth(s.HandleCoverCacheState))
	// Token-authenticated: a webhook cannot hold a session cookie.
	r.Post(importerWebhookPath, s.HandleImporterWebhook)
	r.Get("/api/admin/rebuild/status", s.requireAuth(s.HandleRebuildStatus))
	r.Get("/api/admin/quality", s.requireAuth(s.HandleQualitySummary))
	r.Get("/api/admin/quality/queue", s.requireAuth(s.HandleQualityQueue))
	r.Post("/api/admin/enrich", s.requireAuth(s.HandleEnrichStart))
	r.Post("/api/admin/enrich/stop", s.requireAuth(s.HandleEnrichStop))
	r.Get("/api/admin/enrich/status", s.requireAuth(s.HandleEnrichStatus))
	r.Get("/api/admin/enrich/proposals", s.requireAuth(s.HandleEnrichProposals))
	r.Get("/api/admin/proposals", s.requireAuth(s.HandlePendingProposals))
	r.Post("/api/admin/enrich/apply", s.requireAuth(s.HandleEnrichApply))
	r.Get("/api/admin/capabilities", s.requireAuth(s.HandleCapabilities))
	r.Get("/api/admin/rate-limits", s.requireAuth(s.HandleRateLimits))
	r.Get("/api/admin/review", s.requireAuth(s.HandleReviewQueue))
	r.Post("/api/admin/review/{id}/resolve", s.requireAuth(s.HandleReviewResolve))
	r.Put("/api/admin/review/{id}/lock", s.requireAuth(s.HandleReviewLock))
	r.Post("/api/admin/review/{id}/rescore", s.requireAuth(s.HandleReviewRescore))
	r.Post("/api/admin/covers/upgrade", s.requireAuth(s.HandleCoverUpgrade))
	r.Get("/api/admin/repair", s.requireAuth(s.HandleRepairStatus))
	r.Post("/api/admin/repair/check", s.requireAuth(s.HandleRepairCheck))
	r.Post("/api/admin/repair/apply", s.requireAuth(s.HandleRepairApply))
	r.Get("/api/openlibrary/search", s.HandleOpenLibrarySearch)
	r.Get("/covers/{id}.jpg", s.HandleCover)
	r.Get("/download/{id}", s.HandleDownload)
	r.Get("/api/email/status", s.HandleEmailStatus)
	r.Post("/api/books/{id}/email", s.HandleEmailBook)

	r.Handle("/*", http.FileServer(http.FS(publicFS)))
	return r
}

type authorRangeBucket struct {
	Label    string
	Selector string
	Start    string
	End      string
}

var defaultAuthorBuckets = []authorRangeBucket{
	{Label: "A-D", Selector: "a-d", Start: "A", End: "D"},
	{Label: "E-H", Selector: "e-h", Start: "E", End: "H"},
	{Label: "I-L", Selector: "i-l", Start: "I", End: "L"},
	{Label: "M-P", Selector: "m-p", Start: "M", End: "P"},
	{Label: "Q-T", Selector: "q-t", Start: "Q", End: "T"},
	{Label: "U-Z", Selector: "u-z", Start: "U", End: "Z"},
	{Label: "Other", Selector: "other", Start: "#", End: "#"},
}

func (s *Server) HandleCatalog(w http.ResponseWriter, r *http.Request) {
	selector := strings.TrimSpace(r.URL.Query().Get("authors"))
	if selector != "" {
		s.handleAuthorRangeFeed(w, r, selector)
		return
	}
	s.handleCatalogNavigation(w, r)
}

func (s *Server) HandleAuthorsCatalog(w http.ResponseWriter, r *http.Request) {
	selector := strings.TrimSpace(r.URL.Query().Get("authors"))
	if selector != "" {
		s.handleAuthorRangeFeed(w, r, selector)
		return
	}
	s.handleCatalogNavigation(w, r)
}

func (s *Server) HandleSeriesCatalog(w http.ResponseWriter, r *http.Request) {
	series := strings.TrimSpace(r.URL.Query().Get("series"))
	if series == "" {
		s.handleSeriesNavigation(w, r)
		return
	}
	s.handleSeriesBooksFeed(w, r, series)
}

func (s *Server) handleSeriesNavigation(w http.ResponseWriter, r *http.Request) {
	counts, err := s.db.GetSeriesCounts()
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/atom+xml;profile=opds-catalog;kind=navigation;charset=utf-8")
	fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><feed xmlns="http://www.w3.org/2005/Atom">`)
	fmt.Fprint(w, `<title>GoPDS Library - Series</title><id>gopds:series</id>`)
	fmt.Fprintf(w, `<updated>%s</updated>`, time.Now().UTC().Format(time.RFC3339))
	fmt.Fprint(w, `<link rel="self" href="/opds/series" type="application/atom+xml;profile=opds-catalog;kind=navigation"/>`)
	fmt.Fprint(w, `<link rel="start" href="/opds" type="application/atom+xml;profile=opds-catalog;kind=navigation"/>`)

	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return strings.ToLower(keys[i]) < strings.ToLower(keys[j]) })

	for _, seriesName := range keys {
		count := counts[seriesName]
		href := fmt.Sprintf("/opds/series?series=%s&page=1&limit=100", url.QueryEscape(seriesName))
		fmt.Fprintf(w, `    <entry>
        <title>%s (%d)</title>
        <id>gopds:series:%s</id>
        <link rel="subsection" href="%s" type="application/atom+xml;profile=opds-catalog;kind=acquisition"/>
    </entry>`, html.EscapeString(seriesName), count, html.EscapeString(strings.ToLower(seriesName)), html.EscapeString(href))
	}
	fmt.Fprint(w, `</feed>`)
}

func (s *Server) handleSeriesBooksFeed(w http.ResponseWriter, r *http.Request, seriesName string) {
	page := parseIntDefault(r.URL.Query().Get("page"), 1)
	if page < 1 {
		page = 1
	}
	limit := parseIntDefault(r.URL.Query().Get("limit"), 100)
	if limit < 1 {
		limit = 100
	}
	if limit > 250 {
		limit = 250
	}

	total, err := s.db.CountBooksBySeries(seriesName) // Assumes DB helper
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	lastPage := 1
	if total > 0 {
		lastPage = (total + limit - 1) / limit
	}
	if page > lastPage {
		page = lastPage
	}
	offset := (page - 1) * limit

	books, err := s.db.GetBooksBySeries(seriesName, limit, offset) // Assumes DB helper
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	base := fmt.Sprintf("/opds/series?series=%s&limit=%d", url.QueryEscape(seriesName), limit)
	self := fmt.Sprintf("%s&page=%d", base, page)
	first := fmt.Sprintf("%s&page=1", base)
	last := fmt.Sprintf("%s&page=%d", base, lastPage)

	w.Header().Set("Content-Type", "application/atom+xml;profile=opds-catalog;kind=acquisition;charset=utf-8")
	fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><feed xmlns="http://www.w3.org/2005/Atom">`)
	fmt.Fprintf(w, `<title>GoPDS Library - Series: %s (%d)</title>`, html.EscapeString(seriesName), total)
	fmt.Fprintf(w, `<id>gopds:series:%s:%d</id>`, html.EscapeString(strings.ToLower(seriesName)), page)
	fmt.Fprintf(w, `<updated>%s</updated>`, time.Now().UTC().Format(time.RFC3339))
	fmt.Fprintf(w, `<link rel="self" href="%s" type="application/atom+xml;profile=opds-catalog;kind=acquisition"/>`, html.EscapeString(self))
	fmt.Fprint(w, `<link rel="up" href="/opds/series" type="application/atom+xml;profile=opds-catalog;kind=navigation"/>`)
	fmt.Fprintf(w, `<link rel="first" href="%s" type="application/atom+xml;profile=opds-catalog;kind=acquisition"/>`, html.EscapeString(first))
	fmt.Fprintf(w, `<link rel="last" href="%s" type="application/atom+xml;profile=opds-catalog;kind=acquisition"/>`, html.EscapeString(last))

	if page > 1 {
		prev := fmt.Sprintf("%s&page=%d", base, page-1)
		fmt.Fprintf(w, `<link rel="previous" href="%s" type="application/atom+xml;profile=opds-catalog;kind=acquisition"/>`, html.EscapeString(prev))
	}
	if page < lastPage {
		next := fmt.Sprintf("%s&page=%d", base, page+1)
		fmt.Fprintf(w, `<link rel="next" href="%s" type="application/atom+xml;profile=opds-catalog;kind=acquisition"/>`, html.EscapeString(next))
	}

	for _, b := range books {
		writeOPDSEntry(w, b)
	}
	fmt.Fprint(w, `</feed>`)
}

func (s *Server) HandleCategoriesCatalog(w http.ResponseWriter, r *http.Request) {
	category := strings.TrimSpace(r.URL.Query().Get("category"))
	subcategory := strings.TrimSpace(r.URL.Query().Get("subcategory"))
	if category == "" {
		s.handleCategoryNavigation(w, r)
		return
	}
	if subcategory != "" {
		s.handleCategoryBooksFeed(w, r, category, subcategory)
		return
	}
	subCounts, err := s.db.GetSubcategoryCounts(category)
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	if len(subCounts) == 0 {
		s.handleCategoryBooksFeed(w, r, category, "")
		return
	}
	s.handleSubcategoryNavigation(w, r, category, subCounts)
}

func (s *Server) handleCatalogNavigation(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/atom+xml;profile=opds-catalog;kind=navigation;charset=utf-8")
	fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><feed xmlns="http://www.w3.org/2005/Atom">`)
	fmt.Fprint(w, `<title>GoPDS Library</title><id>gopds:catalog:root</id>`)
	fmt.Fprintf(w, `<updated>%s</updated>`, time.Now().UTC().Format(time.RFC3339))
	fmt.Fprint(w, `<link rel="self" href="/opds" type="application/atom+xml;profile=opds-catalog;kind=navigation"/>`)

	for _, b := range defaultAuthorBuckets {
		count, err := s.db.CountBooksByAuthorRange(b.Start, b.End, false)
		if err != nil {
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		href := fmt.Sprintf("/opds?authors=%s&page=1&limit=100", url.QueryEscape(b.Selector))
		fmt.Fprintf(w, `
    <entry>
        <title>Authors %s (%d)</title>
        <id>gopds:authors:%s</id>
        <link rel="subsection" href="%s" type="application/atom+xml;profile=opds-catalog;kind=acquisition"/>
    </entry>`, html.EscapeString(b.Label), count, html.EscapeString(b.Selector), html.EscapeString(href))
	}
	seriesCounts, err := s.db.GetSeriesCounts()
	if err == nil && len(seriesCounts) > 0 {
		total := 0
		for _, c := range seriesCounts {
			total += c
		}
		fmt.Fprintf(w, `
	<entry>
        <title>Browse by Series (%d)</title>
        <id>gopds:series</id>
        <link rel="subsection" href="/opds/series" type="application/atom+xml;profile=opds-catalog;kind=navigation"/>
    </entry>`, total)
	}
	categoryCounts, err := s.db.GetCategoryCounts()
	if err == nil && len(categoryCounts) > 0 {
		total := 0
		for _, c := range categoryCounts {
			total += c
		}
		fmt.Fprintf(w, `
    <entry>
        <title>Browse by Category (%d)</title>
        <id>gopds:categories</id>
        <link rel="subsection" href="/opds/categories" type="application/atom+xml;profile=opds-catalog;kind=navigation"/>
    </entry>`, total)
	}
	fmt.Fprint(w, `</feed>`)
}

func (s *Server) handleAuthorRangeFeed(w http.ResponseWriter, r *http.Request, selector string) {
	start, end, label, err := parseAuthorRangeSelector(selector)
	if err != nil {
		http.Error(w, "Invalid authors selector. Use authors=a or authors=a-d", http.StatusBadRequest)
		return
	}

	page := parseIntDefault(r.URL.Query().Get("page"), 1)
	if page < 1 {
		page = 1
	}
	limit := parseIntDefault(r.URL.Query().Get("limit"), 100)
	if limit < 1 {
		limit = 100
	}
	if limit > 250 {
		limit = 250
	}

	total, err := s.db.CountBooksByAuthorRange(start, end, false)
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	lastPage := 1
	if total > 0 {
		lastPage = (total + limit - 1) / limit
	}
	if page > lastPage {
		page = lastPage
	}
	offset := (page - 1) * limit

	books, err := s.db.GetBooksByAuthorRange(start, end, false, limit, offset)
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	base := fmt.Sprintf("/opds?authors=%s&limit=%d", url.QueryEscape(strings.ToLower(selector)), limit)
	self := fmt.Sprintf("%s&page=%d", base, page)
	first := fmt.Sprintf("%s&page=1", base)
	last := fmt.Sprintf("%s&page=%d", base, lastPage)

	w.Header().Set("Content-Type", "application/atom+xml;profile=opds-catalog;kind=acquisition;charset=utf-8")
	fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><feed xmlns="http://www.w3.org/2005/Atom">`)
	fmt.Fprintf(w, `<title>GoPDS Library - Authors %s (%d)</title>`, html.EscapeString(label), total)
	fmt.Fprintf(w, `<id>gopds:authors:%s:page:%d</id>`, html.EscapeString(strings.ToLower(selector)), page)
	fmt.Fprintf(w, `<updated>%s</updated>`, time.Now().UTC().Format(time.RFC3339))
	fmt.Fprintf(w, `<link rel="self" href="%s" type="application/atom+xml;profile=opds-catalog;kind=acquisition"/>`, html.EscapeString(self))
	fmt.Fprint(w, `<link rel="start" href="/opds" type="application/atom+xml;profile=opds-catalog;kind=navigation"/>`)
	fmt.Fprint(w, `<link rel="up" href="/opds" type="application/atom+xml;profile=opds-catalog;kind=navigation"/>`)
	fmt.Fprintf(w, `<link rel="first" href="%s" type="application/atom+xml;profile=opds-catalog;kind=acquisition"/>`, html.EscapeString(first))
	fmt.Fprintf(w, `<link rel="last" href="%s" type="application/atom+xml;profile=opds-catalog;kind=acquisition"/>`, html.EscapeString(last))
	if page > 1 {
		prev := fmt.Sprintf("%s&page=%d", base, page-1)
		fmt.Fprintf(w, `<link rel="previous" href="%s" type="application/atom+xml;profile=opds-catalog;kind=acquisition"/>`, html.EscapeString(prev))
	}
	if page < lastPage {
		next := fmt.Sprintf("%s&page=%d", base, page+1)
		fmt.Fprintf(w, `<link rel="next" href="%s" type="application/atom+xml;profile=opds-catalog;kind=acquisition"/>`, html.EscapeString(next))
	}

	for _, b := range books {
		writeOPDSEntry(w, b)
	}
	fmt.Fprint(w, `</feed>`)
}

func (s *Server) handleCategoryNavigation(w http.ResponseWriter, r *http.Request) {
	counts, err := s.db.GetCategoryCounts()
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/atom+xml;profile=opds-catalog;kind=navigation;charset=utf-8")
	fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><feed xmlns="http://www.w3.org/2005/Atom">`)
	fmt.Fprint(w, `<title>GoPDS Library - Categories</title><id>gopds:categories</id>`)
	fmt.Fprintf(w, `<updated>%s</updated>`, time.Now().UTC().Format(time.RFC3339))
	fmt.Fprint(w, `<link rel="self" href="/opds/categories" type="application/atom+xml;profile=opds-catalog;kind=navigation"/>`)
	fmt.Fprint(w, `<link rel="start" href="/opds" type="application/atom+xml;profile=opds-catalog;kind=navigation"/>`)

	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return strings.ToLower(keys[i]) < strings.ToLower(keys[j]) })

	for _, category := range keys {
		count := counts[category]
		href := "/opds/categories?category=" + url.QueryEscape(category)
		fmt.Fprintf(w, `
    <entry>
        <title>%s (%d)</title>
        <id>gopds:category:%s</id>
        <link rel="subsection" href="%s" type="application/atom+xml;profile=opds-catalog;kind=navigation"/>
    </entry>`,
			html.EscapeString(category), count, html.EscapeString(strings.ToLower(category)), html.EscapeString(href))
	}

	fmt.Fprint(w, `</feed>`)
}

func (s *Server) handleSubcategoryNavigation(w http.ResponseWriter, r *http.Request, category string, subCounts map[string]int) {
	w.Header().Set("Content-Type", "application/atom+xml;profile=opds-catalog;kind=navigation;charset=utf-8")
	fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><feed xmlns="http://www.w3.org/2005/Atom">`)
	fmt.Fprintf(w, `<title>GoPDS Library - %s</title>`, html.EscapeString(category))
	fmt.Fprintf(w, `<id>gopds:category:%s</id>`, html.EscapeString(strings.ToLower(category)))
	fmt.Fprintf(w, `<updated>%s</updated>`, time.Now().UTC().Format(time.RFC3339))
	fmt.Fprintf(w, `<link rel="self" href="/opds/categories?category=%s" type="application/atom+xml;profile=opds-catalog;kind=navigation"/>`, url.QueryEscape(category))
	fmt.Fprint(w, `<link rel="up" href="/opds/categories" type="application/atom+xml;profile=opds-catalog;kind=navigation"/>`)

	keys := make([]string, 0, len(subCounts))
	for k := range subCounts {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return strings.ToLower(keys[i]) < strings.ToLower(keys[j]) })

	totalHref := fmt.Sprintf("/opds/categories?category=%s&page=1&limit=100", url.QueryEscape(category))
	totalCount, _ := s.db.CountBooksByCategory(category, "")
	fmt.Fprintf(w, `
    <entry>
        <title>All in %s (%d)</title>
        <id>gopds:category:%s:all</id>
        <link rel="subsection" href="%s" type="application/atom+xml;profile=opds-catalog;kind=acquisition"/>
    </entry>`, html.EscapeString(category), totalCount, html.EscapeString(strings.ToLower(category)), html.EscapeString(totalHref))

	for _, sub := range keys {
		count := subCounts[sub]
		href := fmt.Sprintf("/opds/categories?category=%s&subcategory=%s&page=1&limit=100", url.QueryEscape(category), url.QueryEscape(sub))
		fmt.Fprintf(w, `
    <entry>
        <title>%s / %s (%d)</title>
        <id>gopds:category:%s:%s</id>
        <link rel="subsection" href="%s" type="application/atom+xml;profile=opds-catalog;kind=acquisition"/>
    </entry>`,
			html.EscapeString(category), html.EscapeString(sub), count,
			html.EscapeString(strings.ToLower(category)), html.EscapeString(strings.ToLower(sub)),
			html.EscapeString(href))
	}
	fmt.Fprint(w, `</feed>`)
}

func (s *Server) handleCategoryBooksFeed(w http.ResponseWriter, r *http.Request, category, subcategory string) {
	page := parseIntDefault(r.URL.Query().Get("page"), 1)
	if page < 1 {
		page = 1
	}
	limit := parseIntDefault(r.URL.Query().Get("limit"), 100)
	if limit < 1 {
		limit = 100
	}
	if limit > 250 {
		limit = 250
	}

	total, err := s.db.CountBooksByCategory(category, subcategory)
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	lastPage := 1
	if total > 0 {
		lastPage = (total + limit - 1) / limit
	}
	if page > lastPage {
		page = lastPage
	}
	offset := (page - 1) * limit

	books, err := s.db.GetBooksByCategory(category, subcategory, limit, offset)
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	base := fmt.Sprintf("/opds/categories?category=%s&limit=%d", url.QueryEscape(category), limit)
	if subcategory != "" {
		base += "&subcategory=" + url.QueryEscape(subcategory)
	}
	self := fmt.Sprintf("%s&page=%d", base, page)
	first := fmt.Sprintf("%s&page=1", base)
	last := fmt.Sprintf("%s&page=%d", base, lastPage)
	title := category
	if subcategory != "" {
		title = category + " / " + subcategory
	}

	w.Header().Set("Content-Type", "application/atom+xml;profile=opds-catalog;kind=acquisition;charset=utf-8")
	fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><feed xmlns="http://www.w3.org/2005/Atom">`)
	fmt.Fprintf(w, `<title>GoPDS Library - %s (%d)</title>`, html.EscapeString(title), total)
	fmt.Fprintf(w, `<id>gopds:category:%s:%d</id>`, html.EscapeString(strings.ToLower(title)), page)
	fmt.Fprintf(w, `<updated>%s</updated>`, time.Now().UTC().Format(time.RFC3339))
	fmt.Fprintf(w, `<link rel="self" href="%s" type="application/atom+xml;profile=opds-catalog;kind=acquisition"/>`, html.EscapeString(self))
	fmt.Fprint(w, `<link rel="up" href="/opds/categories" type="application/atom+xml;profile=opds-catalog;kind=navigation"/>`)
	fmt.Fprintf(w, `<link rel="first" href="%s" type="application/atom+xml;profile=opds-catalog;kind=acquisition"/>`, html.EscapeString(first))
	fmt.Fprintf(w, `<link rel="last" href="%s" type="application/atom+xml;profile=opds-catalog;kind=acquisition"/>`, html.EscapeString(last))
	if page > 1 {
		prev := fmt.Sprintf("%s&page=%d", base, page-1)
		fmt.Fprintf(w, `<link rel="previous" href="%s" type="application/atom+xml;profile=opds-catalog;kind=acquisition"/>`, html.EscapeString(prev))
	}
	if page < lastPage {
		next := fmt.Sprintf("%s&page=%d", base, page+1)
		fmt.Fprintf(w, `<link rel="next" href="%s" type="application/atom+xml;profile=opds-catalog;kind=acquisition"/>`, html.EscapeString(next))
	}

	for _, b := range books {
		writeOPDSEntry(w, b)
	}
	fmt.Fprint(w, `</feed>`)
}

func writeOPDSEntry(w io.Writer, b database.Book) {
	safeTitle := html.EscapeString(b.Title)
	safeAuthor := html.EscapeString(b.Author)
	fmt.Fprintf(w, `
    <entry>
        <title>%s</title>
        <id>%d</id>
        <author><name>%s</name></author>`, safeTitle, b.ID, safeAuthor)
	if strings.TrimSpace(b.Category) != "" {
		fmt.Fprintf(w, `<category term="%s" label="%s"/>`, html.EscapeString(b.Category), html.EscapeString(b.Category))
	}
	if strings.TrimSpace(b.Subcategory) != "" {
		label := b.Category + " / " + b.Subcategory
		fmt.Fprintf(w, `<category term="%s" label="%s"/>`, html.EscapeString(label), html.EscapeString(label))
	}
	fmt.Fprintf(w, `
        <link rel="http://opds-spec.org/image" href="/covers/%d.jpg" type="image/jpeg"/>
        <link rel="http://opds-spec.org/acquisition" href="/download/%d" type="application/epub+zip"/>
    </entry>`, b.ID, b.ID)
}

func parseAuthorRangeSelector(selector string) (string, string, string, error) {
	s := strings.ToUpper(strings.TrimSpace(selector))
	if s == "OTHER" || s == "#" {
		return "#", "#", "Other", nil
	}

	if len(s) == 1 && s[0] >= 'A' && s[0] <= 'Z' {
		return s, s, s, nil
	}

	parts := strings.Split(s, "-")
	if len(parts) == 2 && len(parts[0]) == 1 && len(parts[1]) == 1 {
		a := parts[0][0]
		b := parts[1][0]
		if a >= 'A' && a <= 'Z' && b >= 'A' && b <= 'Z' && a <= b {
			return string(a), string(b), fmt.Sprintf("%c-%c", a, b), nil
		}
	}

	return "", "", "", fmt.Errorf("invalid selector")
}

func parseIntDefault(raw string, fallback int) int {
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return fallback
	}
	return v
}

func (s *Server) HandleRoot(w http.ResponseWriter, r *http.Request) {
	accept := strings.ToLower(strings.TrimSpace(r.Header.Get("Accept")))
	ua := strings.ToLower(strings.TrimSpace(r.Header.Get("User-Agent")))

	// Serve OPDS catalog at root for OPDS/e-reader clients, while keeping HTML UI for browsers.
	wantsOPDS := strings.Contains(accept, "application/atom+xml") ||
		strings.Contains(accept, "application/opds+json") ||
		(strings.Contains(accept, "application/xml") && !strings.Contains(accept, "text/html")) ||
		(strings.Contains(accept, "*/*") && !strings.Contains(accept, "text/html")) ||
		strings.Contains(ua, "thorium")

	if wantsOPDS || r.URL.Query().Get("opds") == "1" {
		s.HandleCatalog(w, r)
		return
	}

	indexContent, err := s.uiFS.ReadFile("web/ui/index.html")
	if err != nil {
		http.Error(w, "UI not found", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(indexContent)
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.authenticatedUser(r); !ok {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func (s *Server) HandleAuthStatus(w http.ResponseWriter, r *http.Request) {
	username, ok := s.authenticatedUser(r)
	w.Header().Set("Content-Type", "application/json")
	if !ok {
		_ = json.NewEncoder(w).Encode(authStatusPayload{Authenticated: false})
		return
	}
	_ = json.NewEncoder(w).Encode(authStatusPayload{
		Authenticated: true,
		Username:      username,
	})
}

func (s *Server) HandleAuthLogin(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(s.adminPass) == "" {
		http.Error(w, "Authentication is not configured on server", http.StatusServiceUnavailable)
		return
	}

	var req loginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid JSON body", http.StatusBadRequest)
		return
	}
	req.Username = strings.TrimSpace(req.Username)
	if req.Username == "" {
		req.Username = "admin"
	}

	if req.Username != s.adminUser || req.Password != s.adminPass {
		http.Error(w, "Invalid credentials", http.StatusUnauthorized)
		return
	}

	token, err := generateSessionToken()
	if err != nil {
		http.Error(w, "Failed to create session", http.StatusInternalServerError)
		return
	}

	expiresAt := time.Now().UTC().Add(sessionTTL)
	s.sessionMu.Lock()
	s.sessions[token] = authSession{
		Username:  req.Username,
		ExpiresAt: expiresAt,
	}
	s.sessionMu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Expires:  expiresAt,
		MaxAge:   int(sessionTTL.Seconds()),
		Secure:   r.TLS != nil,
	})

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(authStatusPayload{
		Authenticated: true,
		Username:      req.Username,
	})
}

func (s *Server) HandleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil {
		token := strings.TrimSpace(c.Value)
		if token != "" {
			s.sessionMu.Lock()
			delete(s.sessions, token)
			s.sessionMu.Unlock()
		}
	}

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
		Expires:  time.Unix(0, 0),
		Secure:   r.TLS != nil,
	})

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(authStatusPayload{Authenticated: false})
}

func (s *Server) authenticatedUser(r *http.Request) (string, bool) {
	if strings.TrimSpace(s.adminPass) == "" {
		return "", false
	}

	c, err := r.Cookie(sessionCookieName)
	if err != nil {
		return "", false
	}
	token := strings.TrimSpace(c.Value)
	if token == "" {
		return "", false
	}

	now := time.Now().UTC()
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	sess, ok := s.sessions[token]
	if !ok {
		return "", false
	}
	if now.After(sess.ExpiresAt) {
		delete(s.sessions, token)
		return "", false
	}
	return sess.Username, true
}

func generateSessionToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func (s *Server) HandleBooksJSON(w http.ResponseWriter, r *http.Request) {
	books, err := s.db.GetAllBooks()
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(books); err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
	}
}

func (s *Server) HandleLiveMetadata(w http.ResponseWriter, r *http.Request) {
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

	bookPath, err := s.resolveBookPath(book)
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to read EPUB metadata: %v", err), http.StatusUnprocessableEntity)
		return
	}

	meta, err := scanner.ExtractLiveMetadata(bookPath)
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to read EPUB metadata: %v", err), http.StatusUnprocessableEntity)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(meta)
}

func (s *Server) HandleOpenLibrarySearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	isbn := normalizeISBN(r.URL.Query().Get("isbn"))

	if q == "" {
		title := strings.TrimSpace(r.URL.Query().Get("title"))
		author := strings.TrimSpace(r.URL.Query().Get("author"))
		q = strings.TrimSpace(strings.Join([]string{title, author}, " "))
	}

	if q == "" && isbn == "" {
		http.Error(w, "Query or ISBN is required", http.StatusBadRequest)
		return
	}

	client := &http.Client{Timeout: 12 * time.Second}
	results := make([]metadataCandidate, 0, 20)

	if isbn != "" {
		if olByISBN, err := s.fetchOpenLibraryByISBN(client, isbn); err == nil && olByISBN != nil {
			results = append(results, *olByISBN)
		} else if err != nil {
			log.Printf("open library isbn lookup failed (%s): %v", isbn, err)
		}

		gbByISBN, err := s.fetchGoogleBooks(client, "isbn:"+isbn, 4, "googlebooks:isbn")
		if err == nil {
			results = append(results, gbByISBN...)
		} else if !isRatePaused(err) {
			log.Printf("google books isbn lookup failed (%s): %v", isbn, err)
		}
	}

	if q != "" {
		olSearch, err := s.searchOpenLibrary(client, q, 8)
		if err == nil {
			results = append(results, olSearch...)
		} else if !isRatePaused(err) {
			log.Printf("open library search failed (%s): %v", q, err)
		}

		gbSearch, err := s.fetchGoogleBooks(client, q, 6, "googlebooks:search")
		if err == nil {
			results = append(results, gbSearch...)
		} else if !isRatePaused(err) {
			log.Printf("google books search failed (%s): %v", q, err)
		}
	}

	results = dedupeAndMergeCandidates(results)
	if len(results) > 20 {
		results = results[:20]
	}

	// An empty result set during a rate limit is a throttle, not an absence;
	// answer 429 so the caller can retry rather than conclude nothing exists.
	if len(results) == 0 {
		if notices := rateNotices(); len(notices) > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(notices[0].RetryAfterS))
			w.Header().Set("X-RateLimit-Source", notices[0].Source)
			http.Error(w, rateNoticeText(), http.StatusTooManyRequests)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(metadataSearchPayload{
		NumFound: len(results),
		Query:    q,
		Results:  results,
		Notice:   rateNoticeText(),
	})
}

func (s *Server) searchOpenLibrary(client *http.Client, q string, limit int) ([]metadataCandidate, error) {
	if limit <= 0 {
		limit = 8
	}
	openLibraryURL := openLibraryBase + "/search.json?limit=" + strconv.Itoa(limit) + "&q=" + url.QueryEscape(q)

	var decoded openLibrarySearchResponse
	if err := fetchOpenLibraryJSON(client, openLibraryURL, &decoded); err != nil {
		return nil, err
	}

	results := make([]metadataCandidate, 0, len(decoded.Docs))
	for _, d := range decoded.Docs {
		pubYear := ""
		if d.FirstPublishYear > 0 {
			pubYear = strconv.Itoa(d.FirstPublishYear)
		}
		subjects := uniqueClean(d.Subject)
		if len(subjects) > 12 {
			subjects = subjects[:12]
		}

		candidate := metadataCandidate{
			Source:      "openlibrary:search",
			Title:       strings.TrimSpace(d.Title),
			Author:      firstNonEmpty(d.AuthorName),
			Authors:     uniqueClean(d.AuthorName),
			Language:    firstLanguageCode(d.Language),
			Identifier:  normalizeISBN(firstNonEmpty(d.ISBN)),
			Publisher:   firstNonEmpty(d.Publisher),
			Date:        pubYear,
			Description: "",
			Subjects:    subjects,
			Series:      "",
			SeriesIndex: "",
			Key:         d.Key,
		}

		if strings.TrimSpace(d.Key) != "" {
			if work, err := s.fetchOpenLibraryWork(client, d.Key); err == nil && work != nil {
				if strings.TrimSpace(candidate.Description) == "" {
					candidate.Description = strings.TrimSpace(work.Description.Value)
				}
				if len(candidate.Subjects) == 0 {
					candidate.Subjects = uniqueClean(work.Subjects)
				}
			}
		}

		results = append(results, candidate)
	}
	return results, nil
}

func (s *Server) fetchOpenLibraryByISBN(client *http.Client, isbn string) (*metadataCandidate, error) {
	isbn = normalizeISBN(isbn)
	if isbn == "" {
		return nil, fmt.Errorf("invalid isbn")
	}

	editionURL := openLibraryBase + "/isbn/" + url.PathEscape(isbn) + ".json"
	var edition openLibraryEditionResponse
	if err := fetchOpenLibraryJSON(client, editionURL, &edition); err != nil {
		return nil, err
	}

	candidate := &metadataCandidate{
		Source: "openlibrary:isbn",
		Title:  strings.TrimSpace(edition.Title),
		Author: strings.TrimSpace(edition.ByStatement),
		// by_statement is prose ("Arthur C. Clarke and Frederik Pohl"), not a
		// list, so there is no reliable split to make here. The work lookup
		// below fills the list when it can.
		Authors:     nil,
		Language:    languageFromEdition(edition.Languages),
		Identifier:  pickISBN(edition.ISBN13, edition.ISBN10, isbn),
		Publisher:   firstNonEmpty(edition.Publishers),
		Date:        strings.TrimSpace(edition.PublishDate),
		Description: strings.TrimSpace(edition.Description.Value),
		Subjects:    uniqueClean(edition.Subjects),
		Series:      "",
		SeriesIndex: "",
		Key:         strings.TrimSpace(edition.Key),
	}

	if len(edition.Works) > 0 {
		if work, err := s.fetchOpenLibraryWork(client, edition.Works[0].Key); err == nil && work != nil {
			if strings.TrimSpace(candidate.Title) == "" {
				candidate.Title = strings.TrimSpace(work.Title)
			}
			if strings.TrimSpace(candidate.Description) == "" {
				candidate.Description = strings.TrimSpace(work.Description.Value)
			}
			candidate.Subjects = mergeSubjects(candidate.Subjects, work.Subjects)
		}
	}

	return candidate, nil
}

func (s *Server) fetchOpenLibraryWork(client *http.Client, workKey string) (*openLibraryWorkResponse, error) {
	workKey = strings.TrimSpace(workKey)
	if workKey == "" {
		return nil, fmt.Errorf("empty work key")
	}
	if !strings.HasPrefix(workKey, "/works/") {
		if strings.HasPrefix(workKey, "works/") {
			workKey = "/" + workKey
		} else {
			workKey = "/works/" + strings.TrimPrefix(workKey, "/")
		}
	}

	workURL := openLibraryBase + workKey + ".json"
	var work openLibraryWorkResponse
	if err := fetchOpenLibraryJSON(client, workURL, &work); err != nil {
		return nil, err
	}
	return &work, nil
}

func (s *Server) fetchGoogleBooks(client *http.Client, query string, maxResults int, source string) ([]metadataCandidate, error) {
	if maxResults <= 0 {
		maxResults = 6
	}
	var decoded googleBooksResponse
	if err := fetchGoogleBooksVolumes(client, query, maxResults, &decoded); err != nil {
		return nil, err
	}

	results := make([]metadataCandidate, 0, len(decoded.Items))
	for _, item := range decoded.Items {
		identifier := ""
		for _, ident := range item.VolumeInfo.IndustryIdentifiers {
			if strings.EqualFold(ident.Type, "ISBN_13") {
				identifier = normalizeISBN(ident.Identifier)
				break
			}
		}
		if identifier == "" {
			for _, ident := range item.VolumeInfo.IndustryIdentifiers {
				if strings.EqualFold(ident.Type, "ISBN_10") {
					identifier = normalizeISBN(ident.Identifier)
					break
				}
			}
		}
		if identifier == "" {
			for _, ident := range item.VolumeInfo.IndustryIdentifiers {
				if strings.TrimSpace(ident.Identifier) != "" {
					identifier = strings.TrimSpace(ident.Identifier)
					break
				}
			}
		}

		results = append(results, metadataCandidate{
			Source:      source,
			Title:       strings.TrimSpace(item.VolumeInfo.Title),
			Author:      firstNonEmpty(item.VolumeInfo.Authors),
			Authors:     uniqueClean(item.VolumeInfo.Authors),
			Language:    strings.TrimSpace(item.VolumeInfo.Language),
			Identifier:  identifier,
			Publisher:   strings.TrimSpace(item.VolumeInfo.Publisher),
			Date:        strings.TrimSpace(item.VolumeInfo.PublishedDate),
			Description: strings.TrimSpace(item.VolumeInfo.Description),
			Subjects:    uniqueClean(item.VolumeInfo.Categories),
			Series:      "",
			SeriesIndex: "",
			Key:         strings.TrimSpace(item.ID),
		})
	}

	return results, nil
}

// upstreamError is a non-2xx response from an upstream metadata service.
type upstreamError struct {
	Status     int
	Body       string
	RetryAfter time.Duration
}

func (e *upstreamError) Error() string {
	msg := e.Body
	if len(msg) > 512 {
		msg = msg[:512]
	}
	if msg == "" {
		msg = "upstream returned an error"
	}
	return fmt.Sprintf("%s (%d)", msg, e.Status)
}

func fetchJSON(client *http.Client, endpoint string, target interface{}) error {
	return fetchJSONWithHeaders(client, endpoint, nil, target)
}

func fetchJSONWithHeaders(client *http.Client, endpoint string, headers map[string]string, target interface{}) error {
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	applyOutboundHeaders(req)
	for name, value := range headers {
		req.Header.Set(name, value)
	}

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		upstream := &upstreamError{Status: resp.StatusCode, Body: strings.TrimSpace(string(body))}
		if secs, convErr := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); convErr == nil && secs > 0 {
			upstream.RetryAfter = time.Duration(secs) * time.Second
		}
		return upstream
	}

	if err := json.NewDecoder(resp.Body).Decode(target); err != nil {
		return err
	}
	return nil
}

func applyOutboundHeaders(req *http.Request) {
	// Wikimedia APIs require a descriptive User-Agent; reuse this for all upstream lookups.
	req.Header.Set("User-Agent", "GoPDS/1.0 (+https://github.com/ab0oo/gopds)")
	req.Header.Set("Accept", "application/json, image/*;q=0.9, */*;q=0.8")
}

func dedupeAndMergeCandidates(in []metadataCandidate) []metadataCandidate {
	if len(in) == 0 {
		return in
	}
	out := make([]metadataCandidate, 0, len(in))
	index := make(map[string]int)

	for _, c := range in {
		key := dedupeKey(c)
		if i, ok := index[key]; ok {
			out[i] = mergeCandidates(out[i], c)
			continue
		}
		index[key] = len(out)
		out = append(out, c)
	}
	return out
}

func dedupeKey(c metadataCandidate) string {
	identifier := normalizeISBN(c.Identifier)
	if identifier == "" {
		identifier = strings.ToLower(strings.TrimSpace(c.Identifier))
	}
	title := strings.ToLower(strings.TrimSpace(c.Title))
	author := strings.ToLower(strings.TrimSpace(c.Author))
	if identifier != "" {
		return identifier + "|" + title
	}
	return title + "|" + author
}

func mergeCandidates(base, incoming metadataCandidate) metadataCandidate {
	if len(strings.TrimSpace(incoming.Description)) > len(strings.TrimSpace(base.Description)) {
		base.Description = incoming.Description
	}
	if strings.TrimSpace(base.Language) == "" {
		base.Language = incoming.Language
	}
	if strings.TrimSpace(base.Publisher) == "" {
		base.Publisher = incoming.Publisher
	}
	if strings.TrimSpace(base.Date) == "" {
		base.Date = incoming.Date
	}
	if strings.TrimSpace(base.Identifier) == "" {
		base.Identifier = incoming.Identifier
	}
	if len(base.Subjects) == 0 {
		base.Subjects = incoming.Subjects
	}
	if strings.TrimSpace(base.Author) == "" {
		base.Author = incoming.Author
	}
	if len(base.Authors) < 2 && len(incoming.Authors) > len(base.Authors) {
		// The richer contributor list wins. A merge that kept a one-name list
		// over a two-name one would reintroduce exactly the loss this is for.
		base.Authors = incoming.Authors
		if strings.TrimSpace(base.Author) == "" {
			base.Author = firstNonEmpty(incoming.Authors)
		}
	}
	if strings.TrimSpace(base.Title) == "" {
		base.Title = incoming.Title
	}
	if strings.TrimSpace(base.Key) == "" {
		base.Key = incoming.Key
	}
	if strings.HasPrefix(base.Source, "openlibrary") && strings.HasPrefix(incoming.Source, "googlebooks") {
		return base
	}
	if strings.HasPrefix(base.Source, "googlebooks") && strings.HasPrefix(incoming.Source, "openlibrary") {
		base.Source = incoming.Source
	}
	return base
}

func firstNonEmpty(values []string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func firstLanguageCode(values []string) string {
	if len(values) == 0 {
		return ""
	}
	v := strings.TrimSpace(values[0])
	if strings.HasPrefix(v, "/languages/") {
		return strings.TrimPrefix(v, "/languages/")
	}
	return v
}

func languageFromEdition(values []openLibraryKeyRef) string {
	if len(values) == 0 {
		return ""
	}
	v := strings.TrimSpace(values[0].Key)
	if strings.HasPrefix(v, "/languages/") {
		return strings.TrimPrefix(v, "/languages/")
	}
	return v
}

func pickISBN(isbn13 []string, isbn10 []string, fallback string) string {
	if v := normalizeISBN(firstNonEmpty(isbn13)); v != "" {
		return v
	}
	if v := normalizeISBN(firstNonEmpty(isbn10)); v != "" {
		return v
	}
	return normalizeISBN(fallback)
}

func normalizeISBN(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	raw = strings.ToUpper(raw)
	clean := strings.Builder{}
	for i, r := range raw {
		if r >= '0' && r <= '9' {
			clean.WriteRune(r)
			continue
		}
		if r == 'X' && i == len(raw)-1 {
			clean.WriteRune(r)
		}
	}
	v := clean.String()
	if len(v) == 10 || len(v) == 13 {
		return v
	}
	if len(v) > 13 {
		return v[:13]
	}
	return v
}

func uniqueClean(values []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(values))
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

func mergeSubjects(a []string, b []string) []string {
	combined := append([]string{}, a...)
	combined = append(combined, b...)
	merged := uniqueClean(combined)
	if len(merged) > 15 {
		merged = merged[:15]
	}
	return merged
}

func (s *Server) HandleUpdateMetadata(w http.ResponseWriter, r *http.Request) {
	book, bookPath, ok := s.bookAndPath(w, r)
	if !ok {
		return
	}

	var req metadataRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid JSON body", http.StatusBadRequest)
		return
	}

	live := liveMetadataOf(bookPath)
	// A field the caller did not send falls back to what the file already
	// holds, so an omission cannot destroy anything.
	want := scanner.MetadataUpdate{
		Title:   sentOr(req.Title, live.Title),
		Creator: sentOr(req.Author, live.Author),
		// Only when the caller sends the whole list. Handing back the live
		// list instead would outvote an edit to the single `author` field --
		// the list wins in the writer -- so renaming the primary author of a
		// co-authored book returned 200 OK and changed nothing. 588 books in
		// a 3,836-book library declare two or more dc:creator. With this nil,
		// the single-value path rewrites the primary element and leaves the
		// co-authors, and their attributes, exactly where they are.
		Creators:    sentList(req.Authors),
		Language:    sentOr(req.Language, live.Language),
		Identifier:  sentOr(req.Identifier, live.Identifier),
		Identifiers: sentList(req.Identifiers),
		Publisher:   sentOr(req.Publisher, live.Publisher),
		Date:        sentOr(req.Date, live.Date),
		Description: sentOr(req.Description, live.Description),
		// Only when the caller sends them. Reading subjects back from the
		// file and handing them to the writer prunes whatever the read
		// collapsed: extraction dedupes, so a book declaring "Science
		// fiction" twice came back with six values for seven elements and the
		// write was refused for dropping one. Nothing is lost by leaving this
		// nil -- an unmentioned field is no longer removable by any path.
		Subjects:    sentList(req.Subjects),
		Series:      sentOr(req.Series, live.Series),
		SeriesIndex: sentOr(req.SeriesIndex, live.SeriesIndex),
		// Only the fields the caller actually sent may lose elements.
		DeclaredTags: req.declaredRemovals(),
	}
	applyPrimaryIdentifierEdit(&want, live, req.Identifier != nil, req.Identifiers != nil)
	if msg := identifierAlreadyPresent(live, want, req.Identifier != nil, req.Identifiers != nil); msg != "" {
		http.Error(w, msg, http.StatusBadRequest)
		return
	}
	s.writeMetadata(w, book, bookPath, live, want, req.DryRun)
}

// HandlePatchMetadata edits only the fields present in the body, reading the
// rest back from the file and reporting what moved.
func (s *Server) HandlePatchMetadata(w http.ResponseWriter, r *http.Request) {
	book, bookPath, ok := s.bookAndPath(w, r)
	if !ok {
		return
	}

	var req metadataPatchRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid JSON body", http.StatusBadRequest)
		return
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
		// Subjects deliberately absent: see the PUT handler. It is set below
		// only when the body carried one.
		Series:      live.Series,
		SeriesIndex: live.SeriesIndex,
	}
	// Repeated fields round-trip as lists so an untouched co-authored book
	// keeps every contributor.
	if len(live.Authors) > 1 {
		want.Creators = live.Authors
	}
	if len(live.Identifiers) > 1 {
		want.Identifiers = live.Identifiers
	}

	if req.Title != nil {
		want.Title = strings.TrimSpace(*req.Title)
	}
	if req.Author != nil {
		want.Creator = strings.TrimSpace(*req.Author)
		want.Creators = nil
	}
	if req.Authors != nil {
		want.Creators = trimAll(*req.Authors)
	}
	if req.Language != nil {
		want.Language = strings.TrimSpace(*req.Language)
	}
	if req.Identifier != nil {
		want.Identifier = strings.TrimSpace(*req.Identifier)
		want.Identifiers = nil
	}
	if req.Identifiers != nil {
		want.Identifiers = trimAll(*req.Identifiers)
	}
	if req.Publisher != nil {
		want.Publisher = strings.TrimSpace(*req.Publisher)
	}
	if req.Date != nil {
		want.Date = strings.TrimSpace(*req.Date)
	}
	if req.Description != nil {
		want.Description = strings.TrimSpace(*req.Description)
	}
	if req.Subjects != nil {
		want.Subjects = trimAll(*req.Subjects)
	}
	if req.Series != nil {
		want.Series = strings.TrimSpace(*req.Series)
	}
	if req.SeriesIndex != nil {
		want.SeriesIndex = strings.TrimSpace(*req.SeriesIndex)
	}
	// PATCH reads the rest of the record back from the file, so the only
	// fields it may shorten are the ones in the body.
	want.DeclaredTags = req.declaredRemovals()
	applyPrimaryIdentifierEdit(&want, live, req.Identifier != nil, req.Identifiers != nil)
	if msg := identifierAlreadyPresent(live, want, req.Identifier != nil, req.Identifiers != nil); msg != "" {
		http.Error(w, msg, http.StatusBadRequest)
		return
	}

	s.writeMetadata(w, book, bookPath, live, want, req.DryRun)
}

// writeMetadata is the single place a metadata write happens, so PUT, PATCH
// and proposal-apply all report changes the same way.
func (s *Server) writeMetadata(w http.ResponseWriter, book *database.Book, bookPath string,
	live *scanner.EPUBMetadata, want scanner.MetadataUpdate, dryRun bool) {

	intent, err := resolveMetadataIntent(book.ID, live, want, dryRun)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	meta, err := s.commitMetadata(book, bookPath, intent)
	if err != nil {
		if errors.Is(err, errScanRunning) {
			w.Header().Set("Retry-After", "60")
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		// The file changed and the cache did not. Reporting this as a plain
		// failure would be false: the caller's edit is in the EPUB.
		var stale cacheStaleError
		if errors.As(err, &stale) {
			log.Printf("metadata written but cache stale for %s: %v", bookPath, err)
			http.Error(w, stale.Error(), http.StatusInternalServerError)
			return
		}
		if errors.Is(err, os.ErrPermission) {
			http.Error(w, "Write permission denied for EPUB file", http.StatusForbidden)
			return
		}
		if errors.Is(err, scanner.ErrMetadataTagNotFound()) {
			http.Error(w, "Unable to locate metadata tags in EPUB", http.StatusUnprocessableEntity)
			return
		}
		log.Printf("metadata update error for %s: %v", bookPath, err)
		http.Error(w, "Failed to update EPUB metadata", http.StatusUnprocessableEntity)
		return
	}

	if meta == nil {
		meta = live
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		*writeReport
		Metadata *scanner.EPUBMetadata `json:"metadata"`
	}{writeReport: intent.report, Metadata: meta})
}

// bookAndPath resolves the {id} route param to a book and its file, writing
// the error response itself when either lookup fails.
func (s *Server) bookAndPath(w http.ResponseWriter, r *http.Request) (*database.Book, string, bool) {
	id := chi.URLParam(r, "id")
	book, err := s.db.GetBookByID(id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "Book not found", http.StatusNotFound)
			return nil, "", false
		}
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return nil, "", false
	}
	bookPath, err := s.resolveBookPath(book)
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to locate EPUB: %v", err), http.StatusUnprocessableEntity)
		return nil, "", false
	}
	return book, bookPath, true
}

func trimAll(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, v := range in {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func (s *Server) HandleCoverCandidates(w http.ResponseWriter, r *http.Request) {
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

	bookPath, err := s.resolveBookPath(book)
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to locate EPUB: %v", err), http.StatusUnprocessableEntity)
		return
	}

	options, err := scanner.ListCoverOptions(bookPath)
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to list cover candidates: %v", err), http.StatusUnprocessableEntity)
		return
	}

	// Which candidate is on screen right now is a fact, not a guess: compare
	// each image with the cover actually being served. When nothing matches --
	// the cover came from a sibling file or an online source, or was never
	// extracted -- every candidate reports false, and the editor says so
	// rather than checking the first radio button.
	cachedDigest, haveCached := scanner.CachedCoverDigest(book.ID)

	out := make([]coverCandidate, 0, len(options))
	for _, c := range options {
		key := encodeCoverKey(c.ZipPath)
		out = append(out, coverCandidate{
			Key:        key,
			Name:       c.Name,
			MediaType:  c.MediaType,
			Width:      c.Width,
			Height:     c.Height,
			IsCurrent:  haveCached && c.Digest == cachedDigest,
			Declared:   c.Declared,
			PreviewURL: fmt.Sprintf("/api/books/%d/covers/candidates/%s", book.ID, url.PathEscape(key)),
			Source:     "epub",
			Remote:     false,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		BookID     int              `json:"book_id"`
		Candidates []coverCandidate `json:"candidates"`
	}{
		BookID:     book.ID,
		Candidates: out,
	})
}

func (s *Server) HandleOnlineCoverCandidates(w http.ResponseWriter, r *http.Request) {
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

	bookPath, err := s.resolveBookPath(book)
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to locate EPUB: %v", err), http.StatusUnprocessableEntity)
		return
	}

	meta, _ := scanner.ExtractLiveMetadata(bookPath)
	title := strings.TrimSpace(book.Title)
	author := strings.TrimSpace(book.Author)
	isbn := ""
	if meta != nil {
		if strings.TrimSpace(meta.Title) != "" {
			title = strings.TrimSpace(meta.Title)
		}
		if strings.TrimSpace(meta.Author) != "" {
			author = strings.TrimSpace(meta.Author)
		}
		isbn = normalizeISBN(meta.Identifier)
	}

	client := &http.Client{Timeout: 12 * time.Second}
	candidates := make([]coverCandidate, 0, 12)
	seen := map[string]struct{}{}
	log.Printf("[covers.online] lookup start book_id=%d title=%q author=%q isbn=%q", book.ID, title, author, isbn)

	// Open Library ISBN cover tends to be high quality when ISBN is available.
	if isbn != "" {
		ol := fmt.Sprintf("https://covers.openlibrary.org/b/isbn/%s-L.jpg?default=false", url.PathEscape(isbn))
		ok, rateErr := remoteImageReachable(client, ol)
		if rateErr != nil {
			log.Printf("[covers.online] rate limited book_id=%d: %v", book.ID, rateErr)
		}
		if ok {
			candidates = append(candidates, makeRemoteCoverCandidate(
				ol,
				fmt.Sprintf("Open Library ISBN %s", isbn),
				"openlibrary",
			))
			seen[ol] = struct{}{}
			log.Printf("[covers.online] openlibrary isbn hit book_id=%d url=%s", book.ID, ol)
		} else {
			log.Printf("[covers.online] openlibrary isbn miss book_id=%d url=%s", book.ID, ol)
		}
	} else {
		log.Printf("[covers.online] no isbn available for book_id=%d", book.ID)
	}

	query := strings.TrimSpace(strings.Join([]string{title, author, "book"}, " "))
	if query != "" || isbn != "" {
		gb, err := fetchGoogleBookCoverCandidates(client, query, isbn, 8)
		if err == nil {
			log.Printf("[covers.online] googlebooks candidates book_id=%d query=%q isbn=%q count=%d", book.ID, query, isbn, len(gb))
			for _, c := range gb {
				if _, ok := seen[c.ImageURL]; ok {
					continue
				}
				seen[c.ImageURL] = struct{}{}
				candidates = append(candidates, c)
			}
		} else {
			log.Printf("[covers.online] googlebooks error book_id=%d query=%q isbn=%q err=%v", book.ID, query, isbn, err)
		}
	}

	if query != "" {
		olSearch, err := fetchOpenLibrarySearchCoverCandidates(client, query, 8)
		if err == nil {
			log.Printf("[covers.online] openlibrary search candidates book_id=%d query=%q count=%d", book.ID, query, len(olSearch))
			for _, c := range olSearch {
				if _, ok := seen[c.ImageURL]; ok {
					continue
				}
				seen[c.ImageURL] = struct{}{}
				candidates = append(candidates, c)
			}
		} else {
			log.Printf("[covers.online] openlibrary search error book_id=%d query=%q err=%v", book.ID, query, err)
		}
	}

	if title != "" {
		wiki, err := fetchWikipediaCoverCandidates(client, title, author, 6)
		if err == nil {
			log.Printf("[covers.online] wikipedia candidates book_id=%d title=%q count=%d", book.ID, title, len(wiki))
			for _, c := range wiki {
				if _, ok := seen[c.ImageURL]; ok {
					continue
				}
				seen[c.ImageURL] = struct{}{}
				candidates = append(candidates, c)
			}
		} else {
			log.Printf("[covers.online] wikipedia error book_id=%d title=%q err=%v", book.ID, title, err)
		}
	}

	if query == "" {
		log.Printf("[covers.online] empty query for book_id=%d", book.ID)
	} else {
		log.Printf("[covers.online] query used for book_id=%d query=%q", book.ID, query)
	}

	candidates = rankAndFilterOnlineCovers(client, candidates)
	log.Printf("[covers.online] lookup done book_id=%d total_candidates=%d", book.ID, len(candidates))

	// A rate limit that leaves us with nothing is reported as a throttle, not
	// as "this book has no cover art anywhere".
	notices := rateNotices()
	if len(candidates) == 0 && len(notices) > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(notices[0].RetryAfterS))
		w.Header().Set("X-RateLimit-Source", notices[0].Source)
		http.Error(w, rateNoticeText(), http.StatusTooManyRequests)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		BookID     int              `json:"book_id"`
		Candidates []coverCandidate `json:"candidates"`
		Notice     string           `json:"notice,omitempty"`
		RateLimits []rateNotice     `json:"rate_limits,omitempty"`
	}{
		BookID:     book.ID,
		Candidates: candidates,
		Notice:     rateNoticeText(),
		RateLimits: notices,
	})
}

func (s *Server) HandleCoverCandidateImage(w http.ResponseWriter, r *http.Request) {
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

	bookPath, err := s.resolveBookPath(book)
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to locate EPUB: %v", err), http.StatusUnprocessableEntity)
		return
	}

	key := chi.URLParam(r, "key")
	zipPath, err := decodeCoverKey(key)
	if err != nil {
		http.Error(w, "Invalid cover key", http.StatusBadRequest)
		return
	}

	raw, _, err := scanner.ReadCoverOption(bookPath, zipPath)
	if err != nil {
		http.Error(w, "Cover candidate not found", http.StatusNotFound)
		return
	}

	contentType := "image/jpeg"
	if strings.HasSuffix(strings.ToLower(zipPath), ".png") {
		contentType = "image/png"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(raw)
}

func (s *Server) HandleUpdateCover(w http.ResponseWriter, r *http.Request) {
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

	bookPath, err := s.resolveBookPath(book)
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to locate EPUB: %v", err), http.StatusUnprocessableEntity)
		return
	}

	var req updateCoverRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid JSON body", http.StatusBadRequest)
		return
	}
	req.Key = strings.TrimSpace(req.Key)
	req.ImageURL = strings.TrimSpace(req.ImageURL)
	if req.Key == "" && req.ImageURL == "" {
		http.Error(w, "Cover key or image_url is required", http.StatusBadRequest)
		return
	}

	var raw []byte
	var zipPath string
	if req.ImageURL != "" {
		raw, err = fetchAllowedRemoteImage(req.ImageURL)
		if writeRatePaused(w, err) {
			return
		}
		if err != nil {
			http.Error(w, fmt.Sprintf("Failed to fetch remote cover: %v", err), http.StatusUnprocessableEntity)
			return
		}
	} else {
		zipPath, err = decodeCoverKey(req.Key)
		if err != nil {
			http.Error(w, "Invalid cover key", http.StatusBadRequest)
			return
		}

		raw, _, err = scanner.ReadCoverOption(bookPath, zipPath)
		if err != nil {
			http.Error(w, "Cover candidate not found", http.StatusNotFound)
			return
		}
	}

	cacheJPG, err := scanner.ConvertImageToJPEG(raw)
	if err != nil {
		http.Error(w, fmt.Sprintf("Cover conversion failed: %v", err), http.StatusUnprocessableEntity)
		return
	}

	if req.DryRun {
		oldW, oldH := normalize.CoverDimensions(fmt.Sprintf("./data/covers/%d.jpg", book.ID))
		newW, newH := normalize.ImageDimensions(cacheJPG)
		rep := newWriteReport(book.ID, true)
		rep.note("cover_size", fmt.Sprintf("%dx%d", oldW, oldH), fmt.Sprintf("%dx%d", newW, newH))
		targets := []string{"cache:data/covers"}
		if req.WriteToEPUB {
			targets = append(targets, "epub:cover", "file:cover.jpg")
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(struct {
			*writeReport
			WouldWrite []string `json:"would_write"`
		}{writeReport: rep, WouldWrite: targets})
		return
	}

	coverReport := newWriteReport(book.ID, false)
	if oldW, oldH := normalize.CoverDimensions(fmt.Sprintf("./data/covers/%d.jpg", book.ID)); true {
		newW, newH := normalize.ImageDimensions(cacheJPG)
		coverReport.note("cover_size", fmt.Sprintf("%dx%d", oldW, oldH), fmt.Sprintf("%dx%d", newW, newH))
	}
	beforeEPUB, _ := os.Stat(bookPath)

	if err := os.MkdirAll("./data/covers", 0755); err != nil {
		http.Error(w, fmt.Sprintf("Failed to prepare covers cache: %v", err), http.StatusInternalServerError)
		return
	}
	if err := os.WriteFile(fmt.Sprintf("./data/covers/%d.jpg", book.ID), cacheJPG, 0644); err != nil {
		http.Error(w, fmt.Sprintf("Failed to update cover cache: %v", err), http.StatusInternalServerError)
		return
	}

	if req.WriteToEPUB {
		if req.ImageURL != "" {
			if err := scanner.WriteCoverBytesToEPUB(bookPath, cacheJPG); err != nil {
				http.Error(w, fmt.Sprintf("Failed writing remote cover to EPUB: %v", err), http.StatusUnprocessableEntity)
				return
			}
		} else {
			if err := scanner.WriteCoverToEPUB(bookPath, zipPath); err != nil {
				http.Error(w, fmt.Sprintf("Failed writing cover to EPUB: %v", err), http.StatusUnprocessableEntity)
				return
			}
		}
		localCoverPath := filepath.Join(filepath.Dir(bookPath), "cover.jpg")
		if err := os.WriteFile(localCoverPath, cacheJPG, 0644); err != nil {
			if errors.Is(err, os.ErrPermission) {
				http.Error(w, "Write permission denied for sibling cover.jpg", http.StatusForbidden)
				return
			}
			http.Error(w, fmt.Sprintf("Failed writing sibling cover.jpg: %v", err), http.StatusUnprocessableEntity)
			return
		}
		if info, err := os.Stat(bookPath); err == nil {
			_ = s.db.UpdateBookMetadata(book.ID, book.Title, book.Author, book.Description, info.ModTime())
		}
	}

	if req.WriteToEPUB && beforeEPUB != nil {
		if after, err := os.Stat(bookPath); err == nil {
			coverReport.Bytes = &fieldChange{From: beforeEPUB.Size(), To: after.Size()}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		*writeReport
		OK          bool `json:"ok"`
		WroteToEPUB bool `json:"wrote_to_epub"`
	}{
		writeReport: coverReport,
		OK:          true,
		WroteToEPUB: req.WriteToEPUB,
	})
}

func (s *Server) HandleCover(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	coverPath := fmt.Sprintf("data/covers/%s.jpg", id)
	http.ServeFile(w, r, coverPath)
}

func (s *Server) HandleDownload(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	book, err := s.db.GetBookByID(id)
	if err != nil {
		log.Printf("Download error (ID %s): %v", id, err)
		http.Error(w, "Book not found", http.StatusNotFound)
		return
	}

	bookPath, err := s.resolveBookPath(book)
	if err != nil {
		log.Printf("Download error (ID %s): %v", id, err)
		http.Error(w, "Book file not found", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Disposition", contentDisposition(bookFilename(*book)))
	w.Header().Set("Content-Type", "application/epub+zip")
	http.ServeFile(w, r, bookPath)
}

func (s *Server) HandleRebuildLibrary(w http.ResponseWriter, r *http.Request) {
	s.startScanJob(w, "rebuild")
}

// HandleRescanLibrary rescans incrementally, or re-reads everything when
// ?force=true. The forced path exists because a metadata write advances the
// stored mod time, which makes a plain incremental rescan conclude the file is
// unchanged and skip re-deriving its category and quality score. Unlike a
// rebuild it leaves the cover cache in place.
func (s *Server) HandleRescanLibrary(w http.ResponseWriter, r *http.Request) {
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("force")), "true") {
		s.startScanJob(w, "rescan-force")
		return
	}
	s.startScanJob(w, "rescan")
}

func (s *Server) startScanJob(w http.ResponseWriter, operation string) {
	s.rebuildMu.Lock()
	if s.rebuildState.Running {
		status := s.rebuildState
		s.rebuildMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(status)
		return
	}
	startedAt := time.Now().UTC()
	label := "Rebuild"
	switch operation {
	case "rescan":
		label = "Rescan"
	case "rescan-force":
		label = "Forced rescan"
	}
	s.rebuildState = rebuildStatus{
		Running:   true,
		Operation: operation,
		Phase:     "queued",
		Message:   label + " queued.",
		StartedAt: startedAt,
	}
	status := s.rebuildState
	s.rebuildMu.Unlock()

	go s.runScanJob(operation)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(status)
}

func (s *Server) HandleRebuildStatus(w http.ResponseWriter, r *http.Request) {
	s.rebuildMu.Lock()
	status := s.rebuildState
	s.rebuildMu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(status)
}

func encodeCoverKey(zipPath string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(zipPath))
}

func decodeCoverKey(key string) (string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(key))
	if err != nil {
		return "", err
	}
	p := strings.TrimSpace(string(raw))
	if p == "" {
		return "", fmt.Errorf("empty cover key")
	}
	return p, nil
}

type wikiOpenSearchResponse []any

type wikiSummaryResponse struct {
	Title     string `json:"title"`
	Thumbnail *struct {
		Source string `json:"source"`
	} `json:"thumbnail"`
	OriginalImage *struct {
		Source string `json:"source"`
	} `json:"originalimage"`
}

type wikiSearchResponse struct {
	Query struct {
		Search []struct {
			Title string `json:"title"`
		} `json:"search"`
	} `json:"query"`
}

// fetchWikipediaCoverCandidates looks for the Wikipedia article about this
// specific book and returns its lead image.
//
// Two lookups feed it. opensearch is a *title prefix* match, so it must be
// given the bare book title: appending the author or the word "book" makes it
// match nothing. Full-text search copes with the author in the query and finds
// articles titled like "Foo (novel)", but also returns the author's own page
// and sibling books, so every hit is checked against the book title before its
// image is accepted.
func fetchWikipediaCoverCandidates(client *http.Client, bookTitle, author string, limit int) ([]coverCandidate, error) {
	if limit <= 0 {
		limit = 6
	}
	bookTitle = strings.TrimSpace(bookTitle)
	if bookTitle == "" {
		return nil, nil
	}

	pages := make([]string, 0, limit*2)
	var firstErr error

	opensearchURL := "https://en.wikipedia.org/w/api.php?action=opensearch&format=json&namespace=0&limit=" + strconv.Itoa(limit) + "&search=" + url.QueryEscape(bookTitle)
	var raw wikiOpenSearchResponse
	if err := fetchWikipediaJSON(client, opensearchURL, &raw); err != nil {
		firstErr = err
	} else if len(raw) >= 2 {
		if titlesAny, ok := raw[1].([]any); ok {
			for _, v := range titlesAny {
				if t, ok := v.(string); ok {
					pages = append(pages, t)
				}
			}
		}
	}

	searchURL := "https://en.wikipedia.org/w/api.php?action=query&list=search&format=json&srnamespace=0&srlimit=" + strconv.Itoa(limit) + "&srsearch=" + url.QueryEscape(strings.TrimSpace(bookTitle+" "+author))
	var search wikiSearchResponse
	if err := fetchWikipediaJSON(client, searchURL, &search); err != nil {
		if firstErr != nil {
			return nil, firstErr
		}
	} else {
		for _, hit := range search.Query.Search {
			pages = append(pages, hit.Title)
		}
	}

	out := make([]coverCandidate, 0, len(pages))
	seenPage := map[string]struct{}{}
	seen := map[string]struct{}{}
	for _, title := range pages {
		title = strings.TrimSpace(title)
		if title == "" {
			continue
		}
		if _, ok := seenPage[title]; ok {
			continue
		}
		seenPage[title] = struct{}{}
		if !wikiPageMatchesBook(title, bookTitle, author) {
			continue
		}

		summaryURL := "https://en.wikipedia.org/api/rest_v1/page/summary/" + url.PathEscape(strings.ReplaceAll(title, " ", "_"))
		var summary wikiSummaryResponse
		if err := fetchWikipediaJSON(client, summaryURL, &summary); err != nil {
			continue
		}

		imageURL := ""
		if summary.OriginalImage != nil {
			imageURL = strings.TrimSpace(summary.OriginalImage.Source)
		}
		if imageURL == "" && summary.Thumbnail != nil {
			imageURL = strings.TrimSpace(summary.Thumbnail.Source)
		}
		if imageURL == "" {
			continue
		}
		if !isAllowedRemoteCoverURL(imageURL) {
			continue
		}
		if _, ok := seen[imageURL]; ok {
			continue
		}
		seen[imageURL] = struct{}{}
		out = append(out, makeRemoteCoverCandidate(imageURL, firstNonEmpty([]string{summary.Title, title}), "wikipedia"))
	}
	return out, nil
}

// wikiPageMatchesBook reports whether a Wikipedia article title names this
// book. The article title must equal the book title; a disambiguating suffix
// is accepted only when it marks the page as a book or names the author, so
// "Temple of the Winds (building)" is not mistaken for the novel.
func wikiPageMatchesBook(pageTitle, bookTitle, author string) bool {
	base, qualifier := strings.TrimSpace(pageTitle), ""
	if i := strings.LastIndex(base, " ("); i > 0 && strings.HasSuffix(base, ")") {
		qualifier = strings.ToLower(base[i+2 : len(base)-1])
		base = base[:i]
	}
	base = wikiCompareKey(base)
	if base == "" {
		return false
	}

	// EPUB titles often carry a subtitle or series tag the article title lacks.
	want := []string{bookTitle}
	if i := strings.Index(bookTitle, ":"); i > 0 {
		want = append(want, bookTitle[:i])
	}
	if i := strings.Index(bookTitle, "("); i > 0 {
		want = append(want, bookTitle[:i])
	}
	matched := false
	for _, w := range want {
		if wikiCompareKey(w) == base {
			matched = true
			break
		}
	}
	if !matched {
		return false
	}
	if qualifier == "" {
		return true
	}

	for _, word := range []string{"novel", "book", "novella", "short story", "collection", "anthology", "memoir", "play"} {
		if strings.Contains(qualifier, word) {
			return true
		}
	}
	for _, tok := range strings.Fields(wikiCompareKey(author)) {
		if len(tok) > 2 && strings.Contains(wikiCompareKey(qualifier), tok) {
			return true
		}
	}
	return false
}

// wikiCompareKey lowercases and strips punctuation so titles compare loosely.
func wikiCompareKey(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
		case r == '\'' || r == '\u2019':
			// drop apostrophes so "Wizard's" == "Wizards"
		default:
			b.WriteByte(' ')
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func makeRemoteCoverCandidate(imageURL, name, source string) coverCandidate {
	return coverCandidate{
		Key:        "remote:" + encodeCoverKey(imageURL),
		Name:       strings.TrimSpace(name),
		MediaType:  mediaTypeFromURL(imageURL),
		Width:      0,
		Height:     0,
		IsCurrent:  false,
		PreviewURL: imageURL,
		Source:     source,
		Remote:     true,
		ImageURL:   imageURL,
	}
}

func fetchGoogleBookCoverCandidates(client *http.Client, query string, isbn string, limit int) ([]coverCandidate, error) {
	if limit <= 0 {
		limit = 6
	}
	queries := make([]string, 0, 2)
	if strings.TrimSpace(isbn) != "" {
		queries = append(queries, "isbn:"+normalizeISBN(isbn))
	}
	if strings.TrimSpace(query) != "" {
		queries = append(queries, strings.TrimSpace(query))
	}

	out := make([]coverCandidate, 0, limit)
	seen := map[string]struct{}{}

	for _, q := range queries {
		var decoded googleBooksResponse
		if err := fetchGoogleBooksVolumes(client, q, limit, &decoded); err != nil {
			if isRatePaused(err) {
				break
			}
			continue
		}

		for _, item := range decoded.Items {
			imageURL := pickFirstNonEmpty(
				item.VolumeInfo.ImageLinks.ExtraLarge,
				item.VolumeInfo.ImageLinks.Large,
				item.VolumeInfo.ImageLinks.Medium,
				item.VolumeInfo.ImageLinks.Small,
				item.VolumeInfo.ImageLinks.Thumbnail,
				item.VolumeInfo.ImageLinks.SmallThumbnail,
			)
			imageURL = strings.TrimSpace(imageURL)
			if imageURL == "" {
				continue
			}
			imageURL = normalizeGoogleBooksImageURL(imageURL)
			if !isAllowedRemoteCoverURL(imageURL) {
				continue
			}
			if _, ok := seen[imageURL]; ok {
				continue
			}
			seen[imageURL] = struct{}{}

			name := firstNonEmpty([]string{item.VolumeInfo.Title, "Google Books"})
			out = append(out, makeRemoteCoverCandidate(imageURL, name, "googlebooks"))
		}
	}

	return out, nil
}

func fetchOpenLibrarySearchCoverCandidates(client *http.Client, query string, limit int) ([]coverCandidate, error) {
	if limit <= 0 {
		limit = 8
	}
	openLibraryURL := openLibraryBase + "/search.json?limit=" + strconv.Itoa(limit) + "&q=" + url.QueryEscape(query)
	var decoded openLibrarySearchResponse
	if err := fetchOpenLibraryJSON(client, openLibraryURL, &decoded); err != nil {
		return nil, err
	}

	out := make([]coverCandidate, 0, len(decoded.Docs))
	seen := map[string]struct{}{}
	for _, d := range decoded.Docs {
		if d.CoverI <= 0 {
			continue
		}
		imageURL := fmt.Sprintf("https://covers.openlibrary.org/b/id/%d-L.jpg?default=false", d.CoverI)
		if !isAllowedRemoteCoverURL(imageURL) {
			continue
		}
		if _, ok := seen[imageURL]; ok {
			continue
		}
		seen[imageURL] = struct{}{}
		name := firstNonEmpty([]string{d.Title, "Open Library"})
		out = append(out, makeRemoteCoverCandidate(imageURL, name, "openlibrary"))
	}
	return out, nil
}

func normalizeGoogleBooksImageURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return raw
	}
	if u.Scheme == "" {
		u.Scheme = "https"
	}
	if strings.EqualFold(u.Scheme, "http") {
		u.Scheme = "https"
	}
	q := u.Query()
	q.Del("edge")
	q.Set("img", "1")
	if q.Get("zoom") == "" {
		q.Set("zoom", "2")
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func pickFirstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func mediaTypeFromURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "image/jpeg"
	}
	p := strings.ToLower(u.Path)
	if strings.HasSuffix(p, ".png") {
		return "image/png"
	}
	return "image/jpeg"
}

func isAllowedRemoteCoverURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return false
	}
	allowed := []string{
		"covers.openlibrary.org",
		"books.google.com",
		"books.googleusercontent.com",
		"lh3.googleusercontent.com",
		"upload.wikimedia.org",
		"wikipedia.org",
		"en.wikipedia.org",
	}
	for _, a := range allowed {
		if host == a || strings.HasSuffix(host, "."+a) {
			return true
		}
	}
	return false
}

// remoteImageReachable reports whether a cover URL serves an image.
//
// A bare bool used to mean a rate-limited host was indistinguishable from a
// book with no cover, so candidates vanished with no explanation. The gate now
// records the refusal and the second return value says so, letting callers
// stop asking instead of walking the rest of the list.
func remoteImageReachable(client *http.Client, raw string) (bool, error) {
	if !isAllowedRemoteCoverURL(raw) {
		return false, nil
	}
	if err := coverHostGate.check(); err != nil {
		return false, err
	}
	req, err := http.NewRequest(http.MethodHead, raw, nil)
	if err != nil {
		return false, nil
	}
	applyOutboundHeaders(req)
	res, err := client.Do(req)
	if err != nil {
		return false, nil
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusTooManyRequests {
		upstream := &upstreamError{Status: res.StatusCode}
		if secs, convErr := strconv.Atoi(strings.TrimSpace(res.Header.Get("Retry-After"))); convErr == nil && secs > 0 {
			upstream.RetryAfter = time.Duration(secs) * time.Second
		}
		return false, coverHostGate.pause(upstream, "cover HEAD refused")
	}
	ok := res.StatusCode >= 200 && res.StatusCode < 300
	if ok {
		coverHostGate.succeeded()
	}
	return ok, nil
}

func fetchAllowedRemoteImage(raw string) ([]byte, error) {
	if !isAllowedRemoteCoverURL(raw) {
		return nil, fmt.Errorf("remote URL host is not allowed")
	}
	if err := coverHostGate.check(); err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 20 * time.Second}
	req, err := http.NewRequest(http.MethodGet, raw, nil)
	if err != nil {
		return nil, err
	}
	applyOutboundHeaders(req)
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusTooManyRequests {
		upstream := &upstreamError{Status: res.StatusCode}
		if secs, convErr := strconv.Atoi(strings.TrimSpace(res.Header.Get("Retry-After"))); convErr == nil && secs > 0 {
			upstream.RetryAfter = time.Duration(secs) * time.Second
		}
		return nil, coverHostGate.pause(upstream, "cover download refused")
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, fmt.Errorf("unexpected status: %d", res.StatusCode)
	}
	coverHostGate.succeeded()
	const maxBytes = 10 << 20 // 10MB
	limited := io.LimitReader(res.Body, maxBytes+1)
	b, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if len(b) > maxBytes {
		return nil, fmt.Errorf("remote image too large")
	}
	return b, nil
}

const (
	wikipediaCoverMinWidth  = 200
	wikipediaCoverMinHeight = 300
)

func rankAndFilterOnlineCovers(client *http.Client, in []coverCandidate) []coverCandidate {
	minW := envIntDefault("ONLINE_COVER_MIN_WIDTH", 300)
	minH := envIntDefault("ONLINE_COVER_MIN_HEIGHT", 420)

	out := make([]coverCandidate, 0, len(in))
	for _, c := range in {
		if !c.Remote {
			out = append(out, c)
			continue
		}

		w, h, ok := probeRemoteImageDimensions(client, c.ImageURL)
		if ok {
			c.Width = w
			c.Height = h
		}
		floorW, floorH := minW, minH
		if c.Source == "wikipedia" {
			// Wikipedia hosts book covers under fair use, which caps them at
			// roughly 260x385. Holding them to the general minimum discards
			// every one, so they get their own floor; they are title-matched
			// and still rank below the larger sources.
			floorW, floorH = min(minW, wikipediaCoverMinWidth), min(minH, wikipediaCoverMinHeight)
		}
		if c.Width > 0 && c.Height > 0 && (c.Width < floorW || c.Height < floorH) {
			continue
		}
		out = append(out, c)
	}

	sort.SliceStable(out, func(i, j int) bool {
		a := out[i]
		b := out[j]

		ar := sourcePriorityRank(a.Source)
		br := sourcePriorityRank(b.Source)
		if ar != br {
			return ar < br
		}

		aa := a.Width * a.Height
		ba := b.Width * b.Height
		if aa != ba {
			return aa > ba
		}
		return strings.ToLower(a.Name) < strings.ToLower(b.Name)
	})

	return out
}

func sourcePriorityRank(source string) int {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "googlebooks":
		return 1
	case "openlibrary":
		return 2
	case "wikipedia":
		return 3
	default:
		return 9
	}
}

func probeRemoteImageDimensions(client *http.Client, raw string) (int, int, bool) {
	if !isAllowedRemoteCoverURL(raw) {
		return 0, 0, false
	}
	req, err := http.NewRequest(http.MethodGet, raw, nil)
	if err != nil {
		return 0, 0, false
	}
	applyOutboundHeaders(req)
	res, err := client.Do(req)
	if err != nil {
		return 0, 0, false
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return 0, 0, false
	}

	const sniffLimit = 5 << 20 // 5MB cap for probing dimensions
	b, err := io.ReadAll(io.LimitReader(res.Body, sniffLimit))
	if err != nil {
		return 0, 0, false
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, 0, false
	}
	return cfg.Width, cfg.Height, true
}

func envIntDefault(name string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return fallback
	}
	return v
}

func (s *Server) runScanJob(operation string) {
	label := "Rebuild"
	switch operation {
	case "rescan":
		label = "Rescan"
	case "rescan-force":
		label = "Forced rescan"
	}

	if operation == "rescan-force" {
		s.setRebuildProgress("resetting_db", "Marking every book for a re-read...")
		if err := s.db.MarkAllForRescan(); err != nil {
			s.finishRebuildWithError(fmt.Sprintf("Failed to reset database: %v", err), label)
			return
		}
	}

	if operation == "rebuild" {
		// Rows are re-read in place rather than dropped: review state, locks
		// and download links all hang off the book id.
		s.setRebuildProgress("resetting_db", "Marking every book for a full re-read...")
		if err := s.db.MarkAllForRescan(); err != nil {
			s.finishRebuildWithError(fmt.Sprintf("Failed to reset database: %v", err), label)
			return
		}

		s.setRebuildProgress("clearing_covers", "Clearing covers cache...")
		if err := os.RemoveAll("./data/covers"); err != nil {
			s.finishRebuildWithError(fmt.Sprintf("Failed to clear covers cache: %v", err), label)
			return
		}
		if err := os.MkdirAll("./data/covers", 0755); err != nil {
			s.finishRebuildWithError(fmt.Sprintf("Failed to recreate covers cache: %v", err), label)
			return
		}
	}

	bookPath := strings.TrimSpace(os.Getenv("BOOK_PATH"))
	if bookPath == "" {
		bookPath = "./books"
	}

	s.setRebuildProgress("scanning", "Scanning library...")
	sc := scanner.New(s.db)
	if err := sc.Start(bookPath); err != nil {
		s.finishRebuildWithError(fmt.Sprintf("%s scan failed: %v", label, err), label)
		return
	}
	if operation == "rebuild" {
		s.setRebuildProgress("pruning", "Removing books whose files are gone...")
		removed, err := s.db.PruneMissingBooks(sc.SeenPaths())
		if err != nil {
			s.finishRebuildWithError(fmt.Sprintf("%s scan finished but pruning failed: %v", label, err), label)
			return
		}
		if removed > 0 {
			log.Printf("[rebuild] removed %d books whose files are gone", removed)
		}
	}

	books, err := s.db.GetAllBooks()
	if err != nil {
		s.finishRebuildWithError(fmt.Sprintf("%s finished but listing failed: %v", label, err), label)
		return
	}

	s.rebuildMu.Lock()
	s.rebuildState.Running = false
	s.rebuildState.Phase = "complete"
	s.rebuildState.Message = fmt.Sprintf("%s complete. %d books indexed.", label, len(books))
	s.rebuildState.Error = ""
	s.rebuildState.Count = len(books)
	s.rebuildState.CompletedAt = time.Now().UTC()
	s.rebuildMu.Unlock()
}

func (s *Server) setRebuildProgress(phase, message string) {
	s.rebuildMu.Lock()
	s.rebuildState.Phase = phase
	s.rebuildState.Message = message
	s.rebuildMu.Unlock()
}

func (s *Server) finishRebuildWithError(message string, label string) {
	s.rebuildMu.Lock()
	s.rebuildState.Running = false
	s.rebuildState.Phase = "failed"
	s.rebuildState.Message = label + " failed."
	s.rebuildState.Error = message
	s.rebuildState.CompletedAt = time.Now().UTC()
	s.rebuildMu.Unlock()
}

func (s *Server) resolveBookPath(book *database.Book) (string, error) {
	if book == nil {
		return "", fmt.Errorf("book is nil")
	}

	current := strings.TrimSpace(book.Path)
	if current == "" {
		return "", fmt.Errorf("book path is empty")
	}

	if _, err := os.Stat(current); err == nil {
		return current, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}

	root := strings.TrimSpace(os.Getenv("BOOK_PATH"))
	base := filepath.Base(current)
	if base == "" || strings.EqualFold(base, ".") || strings.EqualFold(base, string(filepath.Separator)) {
		return "", fmt.Errorf("book file missing and cannot infer filename from path %q", current)
	}

	roots := make([]string, 0, 4)
	if root != "" {
		roots = append(roots, root)
	}
	roots = append(roots, "./books")
	if ancestor := nearestExistingDir(current); ancestor != "" {
		roots = append(roots, ancestor)
	}
	if parent := nearestExistingDir(filepath.Dir(current)); parent != "" {
		roots = append(roots, parent)
	}

	recovered, err := findEPUBByBaseNameAcrossRoots(base, roots)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", current, os.ErrNotExist)
	}

	if err := s.db.UpdateBookPath(book.ID, recovered); err != nil {
		log.Printf("failed to update recovered book path for id=%d: %v", book.ID, err)
	} else {
		book.Path = recovered
		log.Printf("recovered missing book path for id=%d: %s -> %s", book.ID, current, recovered)
	}

	return recovered, nil
}

func findEPUBByBaseNameAcrossRoots(base string, roots []string) (string, error) {
	seen := map[string]struct{}{}
	for _, root := range roots {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		cleanRoot := filepath.Clean(root)
		if _, ok := seen[cleanRoot]; ok {
			continue
		}
		seen[cleanRoot] = struct{}{}

		if info, err := os.Stat(cleanRoot); err != nil || !info.IsDir() {
			continue
		}
		match, err := findEPUBByBaseName(cleanRoot, base)
		if err == nil && match != "" {
			return match, nil
		}
	}
	return "", os.ErrNotExist
}

func findEPUBByBaseName(root, base string) (string, error) {
	target := strings.ToLower(strings.TrimSpace(base))
	if target == "" {
		return "", os.ErrNotExist
	}

	var match string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(d.Name()), ".epub") {
			return nil
		}
		if strings.ToLower(d.Name()) == target {
			match = path
			return io.EOF
		}
		return nil
	})
	if errors.Is(err, io.EOF) && match != "" {
		return match, nil
	}
	if match != "" {
		return match, nil
	}
	return "", os.ErrNotExist
}

func nearestExistingDir(path string) string {
	p := filepath.Clean(strings.TrimSpace(path))
	if p == "" {
		return ""
	}
	for {
		info, err := os.Stat(p)
		if err == nil && info.IsDir() {
			return p
		}
		next := filepath.Dir(p)
		if next == p {
			return ""
		}
		p = next
	}
}

// HandleQualitySummary reports aggregate metadata health for the library.
func (s *Server) HandleQualitySummary(w http.ResponseWriter, r *http.Request) {
	summary, err := s.db.GetQualitySummary()
	if err != nil {
		log.Printf("quality summary error: %v", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(summary)
}

// HandleQualityQueue returns the worst-scoring unlocked books, worst first.
// This is the work queue that later enrichment tiers consume.
func (s *Server) HandleQualityQueue(w http.ResponseWriter, r *http.Request) {
	limit := parseIntDefault(r.URL.Query().Get("limit"), 50)
	if limit < 1 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	offset := parseIntDefault(r.URL.Query().Get("offset"), 0)
	if offset < 0 {
		offset = 0
	}
	// A book that cannot be improved sits at the head of this queue forever;
	// offset lets a sweep page past it instead of restarting on it.
	books, err := s.db.GetBooksNeedingWork(limit, offset, time.Time{})
	if err != nil {
		log.Printf("quality queue error: %v", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Count int             `json:"count"`
		Books []database.Book `json:"books"`
	}{Count: len(books), Books: books})
}
