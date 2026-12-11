// SPDX-License-Identifier: MIT

package web

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ab0oo/gopds/internal/database"
	"github.com/ab0oo/gopds/internal/normalize"
	"github.com/ab0oo/gopds/internal/scanner"
	"github.com/go-chi/chi/v5"
)

// Series lookup works from one book outward: find the book on Wikidata, read
// which series it belongs to, list that series' volumes in order, then match
// those volumes against the local library. Nothing is written until the user
// confirms the proposal through HandleSeriesApply.

const maxSeriesApplyItems = 500

var wikidataIDRe = regexp.MustCompile(`^Q\d+$`)

// seriesLocalMatch is a library book believed to be one volume of a series.
type seriesLocalMatch struct {
	BookID      int    `json:"book_id"`
	Title       string `json:"title"`
	Author      string `json:"author"`
	Series      string `json:"series"`
	SeriesIndex string `json:"series_index"`
}

// seriesEntry is one volume of a series as Wikidata lists it.
type seriesEntry struct {
	ID      string             `json:"id"`
	Title   string             `json:"title"`
	Index   string             `json:"index"`
	Matches []seriesLocalMatch `json:"matches"`
}

type seriesProposal struct {
	ID      string        `json:"id"`
	Name    string        `json:"name"`
	Entries []seriesEntry `json:"entries"`
	Matched int           `json:"matched"`
	// AuthorVerified means Wikidata names an author -- on the book or on the
	// series -- and it agrees with this book's author. When false, the series
	// is offered because Wikidata classifies it as a book series and nobody
	// is named either way. The caller is told which, because a confirmed match
	// and a plausible one are not the same thing to act on.
	AuthorVerified bool `json:"author_verified"`
	// Source names where the proposal came from: "wikidata" when the series is
	// recorded there, "filename" when it was read out of the names of the
	// books themselves.
	Source string `json:"source"`
}

type wikidataSearchResponse struct {
	Search []struct {
		ID string `json:"id"`
	} `json:"search"`
}

type sparqlResponse struct {
	Results struct {
		Bindings []map[string]struct {
			Value string `json:"value"`
		} `json:"bindings"`
	} `json:"results"`
}

// Overridable so the lookup can be tested against recorded Wikidata answers
// rather than only against the live endpoint.
var (
	wikidataSPARQLBase = "https://query.wikidata.org/sparql"
	wikidataAPIBase    = "https://www.wikidata.org/w/api.php"
)

func runSPARQL(client *http.Client, query string) ([]map[string]string, error) {
	endpoint := wikidataSPARQLBase + "?format=json&query=" + url.QueryEscape(query)
	var raw sparqlResponse
	if err := fetchWikidataJSON(client, endpoint, &raw); err != nil {
		return nil, err
	}
	rows := make([]map[string]string, 0, len(raw.Results.Bindings))
	for _, b := range raw.Results.Bindings {
		row := make(map[string]string, len(b))
		for k, v := range b {
			row[k] = strings.TrimPrefix(v.Value, "http://www.wikidata.org/entity/")
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// wikidataSeries is a series one specific Wikidata item belongs to.
type wikidataSeries struct {
	BookID string
	ID     string
	Name   string
	// AuthorVerified means Wikidata names an author for the item and it agrees
	// with the local book. Items with no author on record are unverified.
	AuthorVerified bool
}

// findWikidataSeries returns the series the given book belongs to.
//
// A title search alone is ambiguous ("Storm Front" is a Dresden Files novel
// and a Star Trek episode), so items whose recorded author disagrees with the
// local one are dropped, and unverified items are only offered when nothing
// was verified.
func findWikidataSeries(client *http.Client, title, author string) ([]wikidataSeries, error) {
	ids := make([]string, 0, 10)
	seenID := map[string]struct{}{}
	for _, q := range titleVariants(title) {
		endpoint := wikidataAPIBase + "?action=wbsearchentities&format=json&language=en&type=item&limit=10&search=" + url.QueryEscape(q)
		var res wikidataSearchResponse
		if err := fetchWikidataJSON(client, endpoint, &res); err != nil {
			return nil, err
		}
		for _, hit := range res.Search {
			if !wikidataIDRe.MatchString(hit.ID) {
				continue
			}
			if _, ok := seenID[hit.ID]; ok {
				continue
			}
			seenID[hit.ID] = struct{}{}
			ids = append(ids, "wd:"+hit.ID)
		}
		if len(ids) > 0 {
			break
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}

	// Wikidata records series membership in either direction and does not keep
	// the two reciprocal. Asking only for P179 (book -> series) missed every
	// series recorded as P527 (series -> has part), which includes David
	// Weber's Safehold: the books carry no P179 at all, while the series item
	// lists all four of them with ordinals.
	//
	// ?bookSeries is the type test. A title search returns whatever shares the
	// name, so "Total Recall" came back as eleven television seasons and
	// "Bones" as a skeleton, a bouillon and a level of the Backrooms. Every one
	// of those had no author on either item, and the old code offered exactly
	// those as "unverified" when nothing was verified. P31/P279* to Q277759
	// covers book series, novel series, children's book series and literary
	// trilogy, and excludes all of it.
	vals := strings.Join(ids, " ")
	rows, err := runSPARQL(client, `SELECT ?book ?series ?seriesLabel ?authorLabel ?seriesAuthorLabel ?bookSeries WHERE {
  {
    VALUES ?book { `+vals+` }
    ?book wdt:P179 ?series.
  } UNION {
    VALUES ?book { `+vals+` }
    ?series wdt:P527 ?book.
  }
  OPTIONAL { ?book wdt:P50 ?author. }
  OPTIONAL { ?series wdt:P50 ?seriesAuthor. }
  BIND(EXISTS { ?series wdt:P31/wdt:P279* wd:Q277759 } AS ?bookSeries)
  SERVICE wikibase:label { bd:serviceParam wikibase:language "en". }
}`)
	if err != nil {
		return nil, err
	}

	type key struct{ book, series string }
	type state struct {
		name                 string
		hasAuthor, authorHit bool
		bookSeries           bool
	}
	order := []key{}
	found := map[key]*state{}
	for _, row := range rows {
		k := key{row["book"], row["series"]}
		name := strings.TrimSpace(row["seriesLabel"])
		if k.series == "" || name == "" || wikidataIDRe.MatchString(name) {
			continue
		}
		st, ok := found[k]
		if !ok {
			st = &state{name: name}
			found[k] = st
			order = append(order, k)
		}
		if row["bookSeries"] == "true" {
			st.bookSeries = true
		}
		// An author recorded on the series counts as much as one on the book.
		// Safehold names David Weber; a television season names nobody.
		for _, field := range []string{"authorLabel", "seriesAuthorLabel"} {
			a := strings.TrimSpace(row[field])
			if a == "" {
				continue
			}
			st.hasAuthor = true
			if sameAuthor(author, a) {
				st.authorHit = true
			}
		}
	}

	var verified, unverified []wikidataSeries
	for _, k := range order {
		st := found[k]
		ws := wikidataSeries{BookID: k.book, ID: k.series, Name: st.name, AuthorVerified: st.authorHit}
		switch {
		case st.authorHit:
			verified = append(verified, ws)
		case !st.hasAuthor && st.bookSeries:
			// Nobody is named on either item, but Wikidata does say this is a
			// book series. Offered, and flagged as unverified.
			unverified = append(unverified, ws)
		}
		// Anything else -- an author that disagrees, or no author and not a
		// book series -- is dropped rather than put in front of someone as a
		// suggestion they have to recognise as nonsense.
	}
	if len(verified) > 0 {
		return verified, nil
	}
	return unverified, nil
}

// fetchWikidataSeriesEntries lists the volumes of a series in reading order.
// Volumes Wikidata gives no position for sort last with an empty index.
func fetchWikidataSeriesEntries(client *http.Client, seriesID string) ([]seriesEntry, error) {
	if !wikidataIDRe.MatchString(seriesID) {
		return nil, fmt.Errorf("invalid series id %q", seriesID)
	}
	// Both directions again, and the ordinal can be a qualifier on either
	// statement: Safehold's volumes carry theirs on the series' P527
	// statements, not on the books.
	rows, err := runSPARQL(client, `SELECT ?m ?mLabel ?ord WHERE {
  {
    ?m p:P179 ?st. ?st ps:P179 wd:`+seriesID+`.
    OPTIONAL { ?st pq:P1545 ?ord. }
  } UNION {
    wd:`+seriesID+` p:P527 ?st2. ?st2 ps:P527 ?m.
    OPTIONAL { ?st2 pq:P1545 ?ord. }
  }
  SERVICE wikibase:label { bd:serviceParam wikibase:language "en". }
} LIMIT 1000`)
	if err != nil {
		return nil, err
	}

	byID := map[string]int{}
	entries := make([]seriesEntry, 0, len(rows))
	for _, row := range rows {
		id, label, ord := row["m"], strings.TrimSpace(row["mLabel"]), strings.TrimSpace(row["ord"])
		// An item with no English label comes back labelled with its own id;
		// those are chapters and stubs, not books anyone could match.
		if id == "" || label == "" || wikidataIDRe.MatchString(label) {
			continue
		}
		if i, ok := byID[id]; ok {
			if entries[i].Index == "" {
				entries[i].Index = ord
			}
			continue
		}
		byID[id] = len(entries)
		entries = append(entries, seriesEntry{ID: id, Title: label, Index: ord, Matches: []seriesLocalMatch{}})
	}

	sort.SliceStable(entries, func(i, j int) bool {
		a, aok := parseSeriesIndex(entries[i].Index)
		b, bok := parseSeriesIndex(entries[j].Index)
		if aok != bok {
			return aok
		}
		if aok && a != b {
			return a < b
		}
		return strings.ToLower(entries[i].Title) < strings.ToLower(entries[j].Title)
	})
	return entries, nil
}

func parseSeriesIndex(raw string) (float64, bool) {
	f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	return f, err == nil
}

// titleVariants returns the title plus shorter forms with a subtitle or
// trailing annotation removed, most specific first. A series annotation such
// as "Xanth 03 - " is not part of the book's name, so it is removed before
// anything else.
func titleVariants(title string) []string {
	title = normalize.Title(title, "", "").Title
	out := []string{}
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		for _, have := range out {
			if have == v {
				return
			}
		}
		out = append(out, v)
	}
	add(title)
	if i := strings.Index(title, ":"); i > 0 {
		add(title[:i])
	}
	if i := strings.Index(title, "("); i > 0 {
		add(title[:i])
	}
	return out
}

// sameAuthor reports whether two author strings name the same person. It
// leans on normalize.Match with identical titles so only the author decides.
func sameAuthor(a, b string) bool {
	// Undo "Last, First" first: the matcher compares names token by token.
	a, b = normalize.Author(a).Value, normalize.Author(b).Value
	if a == "" || b == "" {
		return false
	}
	return normalize.Match(
		normalize.MatchInput{Title: "x", Author: a},
		normalize.MatchCandidate{Title: "x", Author: b},
	) == normalize.ConfidenceExact
}

// sameBookTitle reports whether a library title names a series volume,
// tolerating a subtitle present on only one side.
func sameBookTitle(local, volume string) bool {
	for _, l := range titleVariants(local) {
		for _, v := range titleVariants(volume) {
			if normalize.Match(
				normalize.MatchInput{Title: l, Author: "x"},
				normalize.MatchCandidate{Title: v, Author: "x"},
			) == normalize.ConfidenceExact {
				return true
			}
		}
	}
	return false
}

// matchSeriesEntries attaches library books to the series volumes they
// correspond to. Only books by the anchor book's author are considered, which
// keeps a common title by someone else out of the series. The anchor is pinned
// to its own Wikidata volume even if its local title would not have matched.
func matchSeriesEntries(entries []seriesEntry, books []database.Book, anchor database.Book, anchorVolumeID string) int {
	candidates := make([]database.Book, 0, 32)
	for _, b := range books {
		if b.ID != anchor.ID && sameAuthor(anchor.Author, b.Author) {
			candidates = append(candidates, b)
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].ID < candidates[j].ID })

	toMatch := func(b database.Book) seriesLocalMatch {
		return seriesLocalMatch{BookID: b.ID, Title: b.Title, Author: b.Author, Series: b.Series, SeriesIndex: b.SeriesIndex}
	}

	anchorPlaced := false
	for i := range entries {
		if entries[i].ID == anchorVolumeID {
			entries[i].Matches = append(entries[i].Matches, toMatch(anchor))
			anchorPlaced = true
		}
	}

	matched := 0
	for i := range entries {
		if !anchorPlaced && sameBookTitle(anchor.Title, entries[i].Title) {
			entries[i].Matches = append(entries[i].Matches, toMatch(anchor))
			anchorPlaced = true
		}
		for _, b := range candidates {
			if sameBookTitle(b.Title, entries[i].Title) {
				entries[i].Matches = append(entries[i].Matches, toMatch(b))
			}
		}
		matched += len(entries[i].Matches)
	}
	return matched
}

// seriesProposalsFromNames reads a series out of the anchor book's own name and
// gathers every library book whose name names the same series.
//
// This is the local half of the lookup. It needs no network, it is exact about
// the volume when the name gives one, and it covers what Wikidata does not:
// of 2,654 books with no series recorded, 171 say which series they belong to
// in their own filename.
//
// The proposal is never written by itself. It arrives alongside anything
// Wikidata offered, labelled source "filename" and never author-verified,
// because the evidence is a naming convention rather than a record.
func seriesProposalsFromNames(anchor database.Book, books []database.Book) []seriesProposal {
	guesses := normalize.SeriesFromName(anchor.Title, nameForSeriesGuess(anchor.Path), anchor.Author)
	if len(guesses) == 0 {
		return nil
	}

	// One pass over the library, grouping every book by the series its name
	// implies, so a proposal can list the whole shelf rather than one book.
	type member struct {
		book  database.Book
		index string
	}
	byName := map[string][]member{}
	display := map[string]string{}
	for _, b := range books {
		for _, g := range normalize.SeriesFromName(b.Title, nameForSeriesGuess(b.Path), b.Author) {
			key := seriesNameKey(g.Name)
			if _, ok := display[key]; !ok {
				display[key] = g.Name
			}
			byName[key] = append(byName[key], member{book: b, index: g.Index})
			break
		}
	}

	out := make([]seriesProposal, 0, len(guesses))
	for _, g := range guesses {
		key := seriesNameKey(g.Name)
		members := byName[key]
		if len(members) == 0 {
			continue
		}
		sort.SliceStable(members, func(i, j int) bool {
			a, aok := parseSeriesIndex(members[i].index)
			b, bok := parseSeriesIndex(members[j].index)
			if aok != bok {
				return aok
			}
			if aok && a != b {
				return a < b
			}
			return strings.ToLower(members[i].book.Title) < strings.ToLower(members[j].book.Title)
		})
		entries := make([]seriesEntry, 0, len(members))
		for _, m := range members {
			entries = append(entries, seriesEntry{
				Title: m.book.Title,
				Index: m.index,
				Matches: []seriesLocalMatch{{
					BookID:      m.book.ID,
					Title:       m.book.Title,
					Author:      m.book.Author,
					Series:      m.book.Series,
					SeriesIndex: m.book.SeriesIndex,
				}},
			})
		}
		name := display[key]
		if name == "" {
			name = g.Name
		}
		out = append(out, seriesProposal{
			ID:      "name:" + key,
			Name:    name,
			Entries: entries,
			Matched: len(entries),
			Source:  "filename",
		})
	}
	return out
}

// seriesNameKey folds case and spacing so "Alex Delaware" and "alex  delaware"
// group together.
func seriesNameKey(name string) string {
	return strings.ToLower(strings.Join(strings.Fields(name), " "))
}

// nameForSeriesGuess is the filename without its directory or extension, which
// is where the series convention lives.
func nameForSeriesGuess(path string) string {
	base := filepath.Base(path)
	if ext := filepath.Ext(base); ext != "" {
		base = strings.TrimSuffix(base, ext)
	}
	return base
}

// HandleSeriesLookup proposes series assignments for a book and its siblings.
// The optional title and author query parameters override the stored values,
// so unsaved corrections in the editor are used for the lookup.
func (s *Server) HandleSeriesLookup(w http.ResponseWriter, r *http.Request) {
	book, err := s.db.GetBookByID(chi.URLParam(r, "id"))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "Book not found", http.StatusNotFound)
			return
		}
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	anchor := *book
	if v := strings.TrimSpace(r.URL.Query().Get("title")); v != "" {
		anchor.Title = v
	}
	if v := strings.TrimSpace(r.URL.Query().Get("author")); v != "" {
		anchor.Author = v
	}
	if strings.TrimSpace(anchor.Title) == "" {
		http.Error(w, "Book has no title to look up", http.StatusBadRequest)
		return
	}

	client := &http.Client{Timeout: 20 * time.Second}
	found, err := findWikidataSeries(client, anchor.Title, anchor.Author)
	if writeWikidataPaused(w, err) {
		return
	}
	if err != nil {
		log.Printf("[series] wikidata lookup error book_id=%d title=%q err=%v", book.ID, anchor.Title, err)
		http.Error(w, "Series lookup failed: Wikidata is unavailable", http.StatusBadGateway)
		return
	}

	books, err := s.db.GetAllBooks()
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	proposals := make([]seriesProposal, 0, len(found))
	seenSeries := map[string]struct{}{}
	for _, ws := range found {
		if _, ok := seenSeries[ws.ID]; ok {
			continue
		}
		seenSeries[ws.ID] = struct{}{}
		entries, err := fetchWikidataSeriesEntries(client, ws.ID)
		// A partial answer would read as "no other books in this series".
		if writeWikidataPaused(w, err) {
			return
		}
		if err != nil {
			log.Printf("[series] wikidata members error book_id=%d series=%s err=%v", book.ID, ws.ID, err)
			continue
		}
		matched := matchSeriesEntries(entries, books, anchor, ws.BookID)
		proposals = append(proposals, seriesProposal{
			ID: ws.ID, Name: ws.Name, Entries: entries, Matched: matched,
			AuthorVerified: ws.AuthorVerified, Source: "wikidata",
		})
	}
	// Wikidata has nothing to say about most books -- 31 of a 42-book sample
	// came back empty because the item or the series link is not there. The
	// books' own names often do: 171 books in a 3,840-book library name a
	// series in their filename or title. Those are proposed too, after
	// anything Wikidata confirmed, and labelled as what they are.
	for _, p := range seriesProposalsFromNames(anchor, books) {
		if _, ok := seenSeries[p.ID]; ok {
			continue
		}
		seenSeries[p.ID] = struct{}{}
		proposals = append(proposals, p)
	}

	verifiedCount := 0
	for _, p := range proposals {
		if p.AuthorVerified {
			verifiedCount++
		}
	}
	log.Printf("[series] lookup book_id=%d title=%q author=%q series=%d verified=%d",
		book.ID, anchor.Title, anchor.Author, len(proposals), verifiedCount)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		BookID int              `json:"book_id"`
		Series []seriesProposal `json:"series"`
	}{BookID: book.ID, Series: proposals})
}

type seriesApplyRequest struct {
	Series string `json:"series"`
	Items  []struct {
		BookID      int    `json:"book_id"`
		SeriesIndex string `json:"series_index"`
	} `json:"items"`
}

type seriesApplyResult struct {
	BookID      int    `json:"book_id"`
	OK          bool   `json:"ok"`
	Series      string `json:"series,omitempty"`
	SeriesIndex string `json:"series_index,omitempty"`
	Error       string `json:"error,omitempty"`
}

// HandleSeriesApply writes one series name, and a per-book index, into each
// listed EPUB and the DB cache. Books are independent: a failure on one is
// reported in its result and does not stop the rest.
func (s *Server) HandleSeriesApply(w http.ResponseWriter, r *http.Request) {
	var req seriesApplyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid JSON body", http.StatusBadRequest)
		return
	}
	req.Series = strings.TrimSpace(req.Series)
	if req.Series == "" {
		http.Error(w, "Series name cannot be empty", http.StatusBadRequest)
		return
	}
	if len(req.Items) == 0 {
		http.Error(w, "No books selected", http.StatusBadRequest)
		return
	}
	if len(req.Items) > maxSeriesApplyItems {
		http.Error(w, "Too many books in one request", http.StatusBadRequest)
		return
	}

	results := make([]seriesApplyResult, 0, len(req.Items))
	updated := 0
	for _, item := range req.Items {
		index := strings.TrimSpace(item.SeriesIndex)
		res := seriesApplyResult{BookID: item.BookID}
		if err := s.applySeriesToBook(item.BookID, req.Series, index); err != nil {
			res.Error = err.Error()
			log.Printf("[series] apply failed book_id=%d series=%q err=%v", item.BookID, req.Series, err)
		} else {
			res.OK = true
			res.Series = req.Series
			res.SeriesIndex = index
			updated++
		}
		results = append(results, res)
	}
	log.Printf("[series] applied series=%q updated=%d of %d", req.Series, updated, len(req.Items))

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Series  string              `json:"series"`
		Updated int                 `json:"updated"`
		Results []seriesApplyResult `json:"results"`
	}{Series: req.Series, Updated: updated, Results: results})
}

func (s *Server) applySeriesToBook(bookID int, series, index string) error {
	book, err := s.db.GetBookByID(strconv.Itoa(bookID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("book not found")
		}
		return errors.New("database error")
	}
	bookPath, err := s.resolveBookPath(book)
	if err != nil {
		return fmt.Errorf("EPUB not found: %v", err)
	}
	if _, err := scanner.UpdateEPUBSeries(bookPath, series, index); err != nil {
		if errors.Is(err, os.ErrPermission) {
			return errors.New("write permission denied for EPUB file")
		}
		return fmt.Errorf("failed to write EPUB: %v", err)
	}
	info, err := os.Stat(bookPath)
	if err != nil {
		return errors.New("EPUB written but its mod time could not be read")
	}
	if err := s.db.UpdateBookSeries(book.ID, series, index, info.ModTime()); err != nil {
		return errors.New("EPUB written but the DB cache was not updated")
	}
	return nil
}

// HandleSeriesFromNames reports every series the library's own filenames imply,
// for review before anything is written.
//
// 171 books in a 3,840-book library name a series that is not recorded on them.
// Reviewing 86 proposed shelves at once is a different job from looking one
// book up, so it gets its own read-only view. Nothing here writes; applying is
// still POST /api/admin/series/apply, one shelf at a time, after a human has
// looked.
func (s *Server) HandleSeriesFromNames(w http.ResponseWriter, r *http.Request) {
	books, err := s.db.GetAllBooks()
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	onlyUnset := !strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("include_set")), "true")

	type row struct {
		BookID      int    `json:"book_id"`
		Title       string `json:"title"`
		Author      string `json:"author"`
		Index       string `json:"index"`
		Rule        string `json:"rule"`
		CurrentName string `json:"current_series"`
	}
	type group struct {
		Name  string `json:"name"`
		Books []row  `json:"books"`
	}

	byKey := map[string]*group{}
	order := []string{}
	considered, named := 0, 0
	for _, b := range books {
		if onlyUnset && strings.TrimSpace(b.Series) != "" {
			continue
		}
		considered++
		guesses := normalize.SeriesFromName(b.Title, nameForSeriesGuess(b.Path), b.Author)
		if len(guesses) == 0 {
			continue
		}
		named++
		g := guesses[0]
		key := seriesNameKey(g.Name)
		grp, ok := byKey[key]
		if !ok {
			grp = &group{Name: g.Name}
			byKey[key] = grp
			order = append(order, key)
		}
		grp.Books = append(grp.Books, row{
			BookID: b.ID, Title: b.Title, Author: b.Author,
			Index: g.Index, Rule: g.Rule, CurrentName: b.Series,
		})
	}

	groups := make([]group, 0, len(order))
	for _, key := range order {
		grp := byKey[key]
		sort.SliceStable(grp.Books, func(i, j int) bool {
			a, aok := parseSeriesIndex(grp.Books[i].Index)
			bb, bok := parseSeriesIndex(grp.Books[j].Index)
			if aok != bok {
				return aok
			}
			if aok && a != bb {
				return a < bb
			}
			return strings.ToLower(grp.Books[i].Title) < strings.ToLower(grp.Books[j].Title)
		})
		groups = append(groups, *grp)
	}
	sort.SliceStable(groups, func(i, j int) bool {
		if len(groups[i].Books) != len(groups[j].Books) {
			return len(groups[i].Books) > len(groups[j].Books)
		}
		return strings.ToLower(groups[i].Name) < strings.ToLower(groups[j].Name)
	})

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Considered int     `json:"books_considered"`
		Named      int     `json:"books_naming_a_series"`
		Series     []group `json:"series"`
		Note       string  `json:"note"`
	}{
		Considered: considered, Named: named, Series: groups,
		Note: "Read from the books' own filenames and titles. Nothing has been written. " +
			"Apply a shelf with POST /api/admin/series/apply after reviewing it.",
	})
}
