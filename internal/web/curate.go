// SPDX-License-Identifier: MIT

package web

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ab0oo/gopds/internal/database"
	"github.com/ab0oo/gopds/internal/normalize"
	"github.com/ab0oo/gopds/internal/scanner"
)

// Curation is what an importer's webhook buys beyond indexing: a newly
// imported book is looked up upstream and its EPUB improved in place -- gaps in
// the metadata filled and a poor cover replaced -- without anyone sweeping the
// library for it.
//
// Configuring WEBHOOK_TOKEN on both ends is taken as consent for that. The
// writes are still the conservative ones the bulk tools make: gaps only, exact
// matches only, never a locked book, and every EPUB write goes through the same
// guard that refuses a rewrite which would lose metadata. WEBHOOK_CURATE=off
// keeps the webhook to indexing alone.

// curateRecentWindow stops an importer that fires twice for one import -- or a
// retry after a timeout -- from paying for the same upstream lookups again.
const curateRecentWindow = 10 * time.Minute

// curateScanBackoff is how long a job waits when a library scan owns the
// database writer.
var curateScanBackoff = 30 * time.Second

// curationEnabled reports whether webhook imports are curated. On unless
// explicitly switched off.
func curationEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("WEBHOOK_CURATE"))) {
	case "0", "off", "false", "no", "disabled":
		return false
	}
	return true
}

// curatesEvent reports whether an importer event brings in a new file.
//
// Only imports and upgrades do. Renames, retags and deletes still index, but
// curating them would re-query upstream for a file already handled -- and a
// retag is the importer rewriting the file, so answering it with another
// rewrite invites the two to take turns on the same book.
func curatesEvent(event string) bool {
	switch strings.ToLower(strings.TrimSpace(event)) {
	case "download", "import", "bookfileimport", "releaseimport", "upgrade":
		return true
	}
	return false
}

// curateHooks are the seams tests replace. Nil fields fall back to the real
// upstream calls.
type curateHooks struct {
	lookup func(client *http.Client, local normalize.MatchInput, isbn string) (*metadataCandidate, normalize.Confidence, error)
	covers func(client *http.Client, isbn string) []coverCandidate
	fetch  func(url string) ([]byte, error)
}

func (s *Server) curateLookup(client *http.Client, local normalize.MatchInput, isbn string) (*metadataCandidate, normalize.Confidence, error) {
	if s.curate != nil && s.curate.lookup != nil {
		return s.curate.lookup(client, local, isbn)
	}
	return s.bestCandidate(client, local, isbn)
}

func (s *Server) curateCovers(client *http.Client, isbn string) []coverCandidate {
	if s.curate != nil && s.curate.covers != nil {
		return s.curate.covers(client, isbn)
	}
	return isbnCoverCandidates(client, isbn)
}

func (s *Server) curateFetch(raw string) ([]byte, error) {
	if s.curate != nil && s.curate.fetch != nil {
		return s.curate.fetch(raw)
	}
	return fetchAllowedRemoteImage(raw)
}

// curateQueue serialises curation. One worker, one book at a time, paced like
// the bulk pass: the upstream quotas are shared, and so is SQLite's writer.
type curateQueue struct {
	mu      sync.Mutex
	jobs    []int
	pending map[int]bool
	running bool
}

func (s *Server) curateQueueState() *curateQueue {
	s.curateOnce.Do(func() {
		s.curateQ = &curateQueue{pending: map[int]bool{}}
	})
	return s.curateQ
}

// enqueueCuration queues books for curation and returns the ids accepted. A
// book already waiting is not queued twice.
func (s *Server) enqueueCuration(ids []int) []int {
	q := s.curateQueueState()
	q.mu.Lock()
	defer q.mu.Unlock()

	accepted := []int{}
	for _, id := range ids {
		if id <= 0 || q.pending[id] {
			continue
		}
		q.pending[id] = true
		q.jobs = append(q.jobs, id)
		accepted = append(accepted, id)
	}
	if len(q.jobs) > 0 && !q.running {
		q.running = true
		go s.runCurator()
	}
	return accepted
}

// runCurator drains the queue, then exits; the next enqueue starts it again.
func (s *Server) runCurator() {
	q := s.curateQueueState()
	client := &http.Client{Timeout: enrichHTTPTimeout()}
	rate := enrichDefaultRateLimit
	if v := strings.TrimSpace(os.Getenv("ENRICH_RATE_MS")); v != "" {
		if ms, err := strconv.Atoi(v); err == nil && ms > 0 {
			rate = time.Duration(ms) * time.Millisecond
		}
	}

	for {
		q.mu.Lock()
		if len(q.jobs) == 0 {
			q.running = false
			q.mu.Unlock()
			return
		}
		id := q.jobs[0]
		q.jobs = q.jobs[1:]
		q.mu.Unlock()

		// A library scan holds the writer for minutes. Postpone rather than
		// drop: the book is already indexed, and curating it later is fine.
		s.rebuildMu.Lock()
		scanning := s.rebuildState.Running
		s.rebuildMu.Unlock()
		if scanning {
			q.mu.Lock()
			q.jobs = append(q.jobs, id)
			q.mu.Unlock()
			time.Sleep(curateScanBackoff)
			continue
		}

		res := s.curateBook(client, id)
		log.Printf("[curate] %s", res.summary())

		q.mu.Lock()
		delete(q.pending, id)
		q.mu.Unlock()

		time.Sleep(rate)
	}
}

// curateResult is one book's outcome, logged as a single line so a user can
// grep for what happened to a given import.
type curateResult struct {
	BookID  int
	Title   string
	Skipped string   // why nothing was attempted
	Match   string   // confidence of the best upstream match, or why there is none
	Wrote   []string // metadata fields written into the EPUB
	Held    string   // why a match was stored for review instead of written
	Cover   string   // what happened to the cover
	Err     string

	// review is the needs_review marker a held match sets. The rescore at
	// the end rewrites review_flags wholesale, so it must carry this over or
	// the book silently drops out of the review queue.
	review string
}

func (r curateResult) summary() string {
	head := fmt.Sprintf("%d %q:", r.BookID, r.Title)
	if r.Skipped != "" {
		return head + " skipped: " + r.Skipped
	}
	parts := []string{"match " + r.Match}
	switch {
	case len(r.Wrote) > 0:
		parts = append(parts, "wrote "+strings.Join(r.Wrote, ","))
	case r.Held != "":
		parts = append(parts, "held for review: "+r.Held)
	default:
		parts = append(parts, "no metadata written")
	}
	parts = append(parts, "cover "+r.Cover)
	if r.Err != "" {
		parts = append(parts, "error: "+r.Err)
	}
	return head + " " + strings.Join(parts, "; ")
}

// curateBook improves one book's EPUB from upstream sources.
//
// It runs in two phases. Everything slow -- upstream lookups, the cover
// download -- happens first, holding nothing. Only then does it take the
// database write lock it shares with webhook indexing, for the writes alone.
// Without that, a burst of import webhooks kept SQLite's single writer busy
// past the busy timeout and curation writes failed with SQLITE_BUSY.
func (s *Server) curateBook(client *http.Client, bookID int) curateResult {
	out := curateResult{BookID: bookID, Match: "none", Cover: "unchanged"}

	book, err := s.db.GetBookByID(strconv.Itoa(bookID))
	if err != nil {
		out.Skipped = "book not found"
		return out
	}
	out.Title = book.Title

	// A locked book has been ruled on by a person. The bulk pass never sees
	// one because its work queue filters them out; this path has no queue to
	// do that, so it must check.
	enr, err := s.db.GetEnrichment(bookID)
	if err != nil {
		out.Skipped = "reading enrichment: " + err.Error()
		return out
	}
	if enr != nil && enr.Locked {
		out.Skipped = "locked"
		return out
	}
	if enr != nil && !enr.AttemptedAt.IsZero() && time.Since(enr.AttemptedAt) < curateRecentWindow {
		out.Skipped = "looked up " + time.Since(enr.AttemptedAt).Round(time.Second).String() + " ago"
		return out
	}

	bookPath, err := s.resolveBookPath(book)
	if err != nil {
		out.Skipped = "book file not found"
		return out
	}
	live, err := scanner.ExtractLiveMetadata(bookPath)
	if err != nil || live == nil {
		out.Skipped = "unreadable EPUB metadata"
		return out
	}
	isbn := scanner.ISBNFromString(live.Identifier)
	flags := ""
	if enr != nil {
		flags = enr.ReviewFlags // from the scan that indexed the book a moment ago
	}

	// Phase 1: network, no locks.
	local := normalize.MatchInput{Title: book.Title, Author: book.Author, Identifier: isbn}
	best, conf, lookupErr := s.curateLookup(client, local, isbn)
	cover := s.prepareCover(client, book.ID, isbn, flags)

	// Phase 2: writes, serialised with webhook indexing.
	s.dbWriteMu.Lock()
	defer s.dbWriteMu.Unlock()

	stamp := s.applyCuratedMetadata(book, live, isbn, best, conf, lookupErr, &out)

	// Re-read first: a metadata write changed the cached row, and the cover
	// step writes that row back.
	if fresh, ferr := s.db.GetBookByID(strconv.Itoa(bookID)); ferr == nil {
		book = fresh
	}
	out.Cover = s.applyCover(book, bookPath, cover)

	if fresh, ferr := s.db.GetBookByID(strconv.Itoa(bookID)); ferr == nil {
		q := scanner.RescoreBook(*fresh, bookPath)
		flags := normalize.FlagsString(q.Flags)
		if out.review != "" {
			flags = strings.Trim(flags+","+out.review, ",")
		}
		if err := s.db.SaveEnrichmentScore(bookID, q.Score, flags); err != nil {
			out.Err = "rescore: " + err.Error()
		}
	}
	if stamp {
		if err := s.db.MarkEnrichmentAttempted(bookID, time.Now().UTC()); err != nil {
			out.Err = strings.TrimPrefix(out.Err+"; marking attempted: "+err.Error(), "; ")
		}
	}
	return out
}

// applyCuratedMetadata writes what an exact match can fill. It reports whether
// the lookup was conclusive enough to stamp the book as attempted; an upstream
// refusal says nothing about the book.
func (s *Server) applyCuratedMetadata(book *database.Book, live *scanner.EPUBMetadata, isbn string,
	best *metadataCandidate, conf normalize.Confidence, lookupErr error, out *curateResult) bool {
	if lookupErr != nil {
		out.Match = "inconclusive (" + describeInconclusive(lookupErr) + ")"
		return false
	}
	if best == nil || conf == normalize.ConfidenceNone {
		return true
	}
	out.Match = conf.String() + " via " + best.Source

	proposals := gapFillProposals(*book, live, *best, conf)
	if len(proposals) == 0 {
		return true
	}
	stored := make([]database.Proposal, 0, len(proposals))
	fields := make([]string, 0, len(proposals))
	for i := range proposals {
		// Open Library answers in MARC codes (eng, ger); an EPUB carries the
		// two-letter form. Write the form readers expect.
		if proposals[i].Field == "language" {
			proposals[i].New = canonicalLanguage(proposals[i].New)
		}
		p := proposals[i]
		stored = append(stored, database.Proposal{
			BookID: p.BookID, Field: p.Field, Old: p.Old, New: p.New,
			Source: p.Source, Confidence: p.Confidence,
		})
		fields = append(fields, p.Field)
	}
	if err := s.db.SaveProposals(stored, time.Now().UTC()); err != nil {
		out.Err = "saving proposals: " + err.Error()
		return true
	}

	if conf != normalize.ConfidenceExact {
		out.Held = conf.String() + " match"
		out.review = "needs_review:" + conf.String()
		_ = s.db.SetEnrichmentReview(book.ID, out.review)
		return true
	}
	if reason := languageHold(live.Language, isbn, best); reason != "" {
		out.Held = reason
		out.review = "needs_review:language"
		_ = s.db.SetEnrichmentReview(book.ID, out.review)
		return true
	}

	res := s.applyProposalsToBook(proposalSelector{BookID: book.ID, Fields: fields}, false)
	if res.Error != "" && res.Error != "nothing to fill" {
		out.Err = res.Error
	}
	out.Wrote = res.Written
	return true
}

// languageHold says why an exact match must not be written unattended, or ""
// if it may.
//
// An exact title-and-author match can still be a different edition: a German
// translation keeps the author and often the title, and writing the English
// edition's blurb into it is not an improvement. An agreeing ISBN identifies
// the edition itself and needs no further check. Without one, the languages
// must be known to agree -- unless the book declares none, in which case there
// is nothing to contradict.
func languageHold(bookLang, isbn string, cand *metadataCandidate) string {
	if isbn != "" && isbn == scanner.ISBNFromString(cand.Identifier) {
		return ""
	}
	b := canonicalLanguage(bookLang)
	if b == "" {
		return ""
	}
	c := canonicalLanguage(cand.Language)
	if c == "" {
		return fmt.Sprintf("book is %q, match gives no language", b)
	}
	if b != c {
		return fmt.Sprintf("book is %q, match is %q", b, c)
	}
	return ""
}

// languageCodes folds the three-letter codes Open Library uses (MARC, which
// matches ISO 639-2/B) and ISO 639-2/T onto the two-letter codes EPUBs and
// Google Books use. Covers the languages a library is likely to hold; anything
// else compares as written.
var languageCodes = map[string]string{
	"eng": "en", "ger": "de", "deu": "de", "fre": "fr", "fra": "fr",
	"spa": "es", "ita": "it", "por": "pt", "dut": "nl", "nld": "nl",
	"swe": "sv", "nor": "no", "nob": "no", "dan": "da", "fin": "fi",
	"pol": "pl", "cze": "cs", "ces": "cs", "rus": "ru", "jpn": "ja",
	"chi": "zh", "zho": "zh", "kor": "ko", "gre": "el", "ell": "el",
	"tur": "tr", "heb": "he", "ara": "ar", "hun": "hu", "lat": "la",
}

func canonicalLanguage(raw string) string {
	v := strings.ToLower(strings.TrimSpace(raw))
	v = strings.TrimPrefix(v, "/languages/")
	if i := strings.IndexAny(v, "-_"); i > 0 {
		v = v[:i] // en-US -> en
	}
	if two, ok := languageCodes[v]; ok {
		return two
	}
	return v
}

// coverPlan is the network half of a cover replacement: the image already
// fetched, or the reason there is none.
type coverPlan struct {
	note       string // outcome when no image was fetched
	image      []byte // downloaded image, ready to install
	from, size string // for the log line
	oldSize    string
}

// prepareCover finds and downloads a replacement for a cover the scan flagged
// as missing, thin or broken, when an ISBN-identified candidate is clearly
// better.
//
// Only ISBN lookups are trusted unattended. A title search can return another
// edition's artwork, and the size score alone would happily swap it in.
func (s *Server) prepareCover(client *http.Client, bookID int, isbn, flags string) coverPlan {
	f := "," + flags + ","
	if !strings.Contains(f, ","+normalize.ReviewThinCover+",") &&
		!strings.Contains(f, ","+normalize.ReviewNoCover+",") &&
		!strings.Contains(f, ","+normalize.ReviewBadCover+",") {
		return coverPlan{note: "unchanged (not flagged)"}
	}
	if isbn == "" {
		return coverPlan{note: "unchanged (flagged, but no ISBN to search by)"}
	}

	curW, curH := normalize.CoverDimensions(fmt.Sprintf("./data/covers/%d.jpg", bookID))
	curScore := normalize.CoverScore("cover.jpg", curW, curH)

	candidates := s.curateCovers(client, isbn)
	if len(candidates) == 0 {
		return coverPlan{note: "unchanged (no candidate for ISBN " + isbn + ")"}
	}
	best := candidates[0]
	if normalize.CoverScore("cover.jpg", best.Width, best.Height) <= curScore*11/10 {
		return coverPlan{note: fmt.Sprintf("unchanged (%dx%d is no clear improvement on %dx%d)", best.Width, best.Height, curW, curH)}
	}
	raw, err := s.curateFetch(best.ImageURL)
	if err != nil {
		return coverPlan{note: "unchanged (fetch failed: " + err.Error() + ")"}
	}
	return coverPlan{
		image: raw, from: best.Source,
		size:    fmt.Sprintf("%dx%d", best.Width, best.Height),
		oldSize: fmt.Sprintf("%dx%d", curW, curH),
	}
}

// applyCover installs a prepared cover and describes the outcome for the log.
func (s *Server) applyCover(book *database.Book, bookPath string, plan coverPlan) string {
	if plan.image == nil {
		return plan.note
	}
	written, err := s.installCover(book, bookPath, plan.image)
	if err != nil {
		if written {
			return "written into the EPUB, then failed: " + err.Error()
		}
		return "unchanged (" + err.Error() + ")"
	}
	return fmt.Sprintf("replaced %s with %s from %s", plan.oldSize, plan.size, plan.from)
}

// installCover overwrites the EPUB's own cover image in place, then refreshes
// the cover.jpg beside the book and the thumbnail cache. The EPUB goes first,
// since it is the write that can be refused. It reports whether the EPUB was
// written, so a later failure is not described as no change.
//
// A book with no declared JPEG/PNG cover is left alone: inventing a cover
// entry means editing the manifest, which is not a change to make unattended.
func (s *Server) installCover(book *database.Book, bookPath string, raw []byte) (bool, error) {
	jpg, err := scanner.ConvertImageToJPEG(raw)
	if err != nil {
		return false, fmt.Errorf("converting cover: %w", err)
	}
	if _, err := scanner.ReplaceCoverImageInPlace(bookPath, raw); err != nil {
		if errors.Is(err, scanner.ErrNoReplaceableCover) {
			return false, fmt.Errorf("the EPUB declares no JPEG/PNG cover to replace")
		}
		return false, fmt.Errorf("writing cover into EPUB: %w", err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(bookPath), "cover.jpg"), jpg, 0644); err != nil {
		return true, fmt.Errorf("writing sibling cover.jpg: %w", err)
	}
	if err := os.MkdirAll("./data/covers", 0755); err != nil {
		return true, fmt.Errorf("preparing cover cache: %w", err)
	}
	if err := os.WriteFile(fmt.Sprintf("./data/covers/%d.jpg", book.ID), jpg, 0644); err != nil {
		return true, fmt.Errorf("writing cover cache: %w", err)
	}
	// The EPUB's modification time moved; record it so the next incremental
	// scan does not re-read the book for a change it already knows about.
	if info, err := os.Stat(bookPath); err == nil {
		_ = s.db.UpdateBookMetadata(book.ID, book.Title, book.Author, book.Description, info.ModTime())
	}
	return true, nil
}

// isbnCoverCandidates gathers covers identified by ISBN alone, ranked by the
// same filter the interactive picker uses.
func isbnCoverCandidates(client *http.Client, isbn string) []coverCandidate {
	candidates := []coverCandidate{}
	seen := map[string]bool{}

	ol := fmt.Sprintf("https://covers.openlibrary.org/b/isbn/%s-L.jpg?default=false", url.PathEscape(isbn))
	if ok, err := remoteImageReachable(client, ol); err == nil && ok {
		candidates = append(candidates, makeRemoteCoverCandidate(ol, "Open Library ISBN "+isbn, "openlibrary"))
		seen[ol] = true
	}
	if gb, err := fetchGoogleBookCoverCandidates(client, "", isbn, 3); err == nil {
		for _, c := range gb {
			if !seen[c.ImageURL] {
				seen[c.ImageURL] = true
				candidates = append(candidates, c)
			}
		}
	}
	return rankAndFilterOnlineCovers(client, candidates)
}
