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
	// Nested means this series is itself part of a larger one.
	Nested bool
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
  BIND(EXISTS { { ?series wdt:P179 ?outer } UNION { ?outer wdt:P527 ?series } } AS ?nested)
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
		// nested means this series is itself part of a larger one, which
		// makes it the more specific answer: a book in both Manticore
		// Ascendant and the Honorverse belongs, usefully, to the former.
		nested bool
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
		if row["nested"] == "true" {
			st.nested = true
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
		ws := wikidataSeries{BookID: k.book, ID: k.series, Name: st.name, AuthorVerified: st.authorHit, Nested: st.nested}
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
		return preferNarrowest(verified), nil
	}
	return preferNarrowest(unverified), nil
}

// preferNarrowest drops the containing series when a contained one is also on
// offer.
//
// A book can be a member of both a sub-series and the universe around it. Of
// "Manticore Ascendant" and "Honorverse", the first is the useful answer: the
// second lists four sub-series and a dozen loose novels and is not a reading
// order at all.
func preferNarrowest(list []wikidataSeries) []wikidataSeries {
	nested := make([]wikidataSeries, 0, len(list))
	for _, ws := range list {
		if ws.Nested {
			nested = append(nested, ws)
		}
	}
	if len(nested) > 0 && len(nested) < len(list) {
		return nested
	}
	return list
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
	// ?isSeries marks a member that is itself a series rather than a book.
	//
	// A series can contain other series. Honorverse lists Honor Harrington
	// (28 parts), Manticore Ascendant (8), Wages of Sin and Beginnings
	// alongside individual novels, so asking for its volumes returned a list
	// in which four entries were shelves, not books, and no amount of title
	// matching could make sense of it.
	rows, err := runSPARQL(client, `SELECT ?m ?mLabel ?ord ?isSeries WHERE {
  {
    ?m p:P179 ?st. ?st ps:P179 wd:`+seriesID+`.
    OPTIONAL { ?st pq:P1545 ?ord. }
  } UNION {
    wd:`+seriesID+` p:P527 ?st2. ?st2 ps:P527 ?m.
    OPTIONAL { ?st2 pq:P1545 ?ord. }
  }
  BIND(EXISTS { { ?m wdt:P527 ?part } UNION { ?part wdt:P179 ?m } } AS ?isSeries)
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
		// A member that has parts of its own is a sub-series. Listing it as
		// a volume puts "Manticore Ascendant" in a list of books.
		if row["isSeries"] == "true" {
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
	// An ARC suffix describes the copy, not the work: no catalogue lists a
	// novel called "A Beautiful Friendship-ARC". Indexing strips it, but a
	// caller may hand us a raw title, so the stripped form is offered here
	// too.
	if stripped := normalize.StripEditionMarker(title); stripped != title {
		out := []string{stripped}
		for _, v := range titleVariantsOf(title) {
			if v != stripped {
				out = append(out, v)
			}
		}
		return out
	}
	return titleVariantsOf(title)
}

func titleVariantsOf(title string) []string {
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
// sameAuthor reports whether two author strings name the same person, treating
// either side as a possible LIST of people.
//
// The editor's author box holds the whole contributor list, semicolon
// separated, so the lookup was handed "David Weber; Timothy Zahn" and compared
// it whole against Wikidata's "David Weber". It matched nothing, and every
// co-authored book -- 588 in a 3,836-book library -- silently returned no
// series at all. A Call to Duty is book one of Manticore Ascendant, Wikidata
// says so plainly, and the lookup said it had never heard of it.
func sameAuthor(a, b string) bool {
	for _, left := range authorCandidates(a) {
		for _, right := range authorCandidates(b) {
			if oneAuthorMatches(left, right) {
				return true
			}
		}
	}
	return false
}

// authorCandidates splits a contributor string into the people in it. The
// separators are the ones libraries and editors actually use; a comma is NOT
// one of them, because "Kellerman, Jonathan" is one person.
func authorCandidates(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	parts := regexp.MustCompile(`\s*(?:;|&|\band\b|\+)\s*`).Split(s, -1)
	out := make([]string, 0, len(parts)+1)
	seen := map[string]struct{}{}
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		if _, dup := seen[strings.ToLower(v)]; dup {
			return
		}
		seen[strings.ToLower(v)] = struct{}{}
		out = append(out, v)
	}
	// The whole string first: a single name containing "and" is commoner than
	// a list, and matching it whole is the stronger signal.
	add(s)
	for _, p := range parts {
		add(p)
	}
	return out
}

func oneAuthorMatches(a, b string) bool {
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

// seriesProposalFromLibrary gathers the books that already record the same
// series as the anchor.
//
// It needs no source at all: the answer is in the catalogue. It is offered
// last, after anything Wikidata or the filenames turned up, and only when no
// other proposal already covers the same series -- those carry volumes this
// one cannot know about, including ones not in the library.
func seriesProposalFromLibrary(anchor database.Book, books []database.Book) []seriesProposal {
	name := strings.TrimSpace(anchor.Series)
	if name == "" {
		return nil
	}
	want := seriesKey(name)
	if want == "" {
		return nil
	}

	members := make([]database.Book, 0, 8)
	for _, b := range books {
		if seriesKey(strings.TrimSpace(b.Series)) == want {
			members = append(members, b)
		}
	}
	if len(members) == 0 {
		return nil
	}
	sort.SliceStable(members, func(i, j int) bool {
		a, aok := parseSeriesIndex(members[i].SeriesIndex)
		b, bok := parseSeriesIndex(members[j].SeriesIndex)
		if aok != bok {
			return aok
		}
		if aok && a != b {
			return a < b
		}
		return strings.ToLower(members[i].Title) < strings.ToLower(members[j].Title)
	})

	entries := make([]seriesEntry, 0, len(members))
	for _, b := range members {
		entries = append(entries, seriesEntry{
			Title: b.Title,
			Index: strings.TrimSpace(b.SeriesIndex),
			Matches: []seriesLocalMatch{{
				BookID: b.ID, Title: b.Title, Author: b.Author,
				Series: b.Series, SeriesIndex: b.SeriesIndex,
			}},
		})
	}
	return []seriesProposal{{
		ID:      "library:" + want,
		Name:    name,
		Entries: entries,
		Matched: len(entries),
		Source:  "library",
	}}
}

// nameAlreadyProposed reports whether a proposal for this series is already in
// the list, so the same shelf is not offered twice.
func nameAlreadyProposed(proposals []seriesProposal, name string) bool {
	want := seriesKey(name)
	for _, p := range proposals {
		if seriesKey(p.Name) == want {
			return true
		}
	}
	return false
}

// wantsAuthorShelf reports whether the caller asked for the author's whole
// shelf regardless of what the sources found.
func wantsAuthorShelf(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("author_shelf")), "true")
}

// seriesProposalFromAuthor offers every book by the anchor's author, unnumbered,
// for a series only the person in front of the screen knows.
//
// It proposes no name and no indices on purpose: inventing either would be
// guessing, and this source exists precisely because there is nothing to guess
// from. The series name box starts from whatever the book already records.
func seriesProposalFromAuthor(anchor database.Book, books []database.Book) []seriesProposal {
	if strings.TrimSpace(anchor.Author) == "" {
		return nil
	}
	members := make([]database.Book, 0, 16)
	for _, b := range books {
		if sameAuthor(anchor.Author, b.Author) {
			members = append(members, b)
		}
	}
	if len(members) < 2 {
		return nil
	}
	sort.SliceStable(members, func(i, j int) bool {
		return strings.ToLower(members[i].Title) < strings.ToLower(members[j].Title)
	})

	entries := make([]seriesEntry, 0, len(members))
	for _, b := range members {
		entries = append(entries, seriesEntry{
			Title: b.Title,
			// No index: the volume order is the one thing this source cannot
			// know, and an index box left empty starts its checkbox unticked.
			Matches: []seriesLocalMatch{{
				BookID: b.ID, Title: b.Title, Author: b.Author,
				Series: b.Series, SeriesIndex: b.SeriesIndex,
			}},
		})
	}
	return []seriesProposal{{
		ID:      "author:" + seriesKey(anchor.Author),
		Name:    strings.TrimSpace(anchor.Series),
		Entries: entries,
		Matched: len(entries),
		Source:  "author",
	}}
}

// mergeWikipediaVolumes takes the article's order as the reading order and
// keeps whatever Wikidata already knew about each volume.
//
// The article is the more complete list; Wikidata is the more structured one.
// A volume Wikidata has keeps its item id, so the anchor book still pins to
// its own volume, and the position comes from the article so the numbering is
// continuous rather than having six blanks after the fourth book.
func mergeWikipediaVolumes(known []seriesEntry, titles []string) []seriesEntry {
	byTitle := map[string]seriesEntry{}
	for _, e := range known {
		byTitle[seriesNameKey(e.Title)] = e
	}

	out := make([]seriesEntry, 0, len(titles))
	used := map[string]struct{}{}
	for i, title := range titles {
		key := seriesNameKey(title)
		entry, ok := byTitle[key]
		if !ok {
			// Match on a leading substring too: Wikidata records "A Mighty
			// Fortress" where an article may show "A Mighty Fortress (novel)"
			// or the reverse.
			for k, e := range byTitle {
				if _, taken := used[k]; taken {
					continue
				}
				if strings.HasPrefix(k, key) || strings.HasPrefix(key, k) {
					entry, ok, key = e, true, k
					break
				}
			}
		}
		if ok {
			used[key] = struct{}{}
			entry.Index = strconv.Itoa(i + 1)
			entry.Matches = []seriesLocalMatch{}
			out = append(out, entry)
			continue
		}
		out = append(out, seriesEntry{
			Title:   title,
			Index:   strconv.Itoa(i + 1),
			Matches: []seriesLocalMatch{},
		})
	}

	// A volume Wikidata listed that the article does not mention is still a
	// volume; dropping it would make the answer less complete, not more.
	for _, e := range known {
		if _, taken := used[seriesNameKey(e.Title)]; taken {
			continue
		}
		e.Matches = []seriesLocalMatch{}
		out = append(out, e)
	}
	return out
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

	books, err := s.db.GetAllBooks()
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	// Asked to define the series by hand, hand over the author's shelf and
	// nothing else. Mixing in what the sources think would be noise -- the
	// point of this path is that they are wrong or silent -- and it needs no
	// upstream, so it still works when Wikidata is rate-limited or down.
	if wantsAuthorShelf(r) {
		proposals := seriesProposalFromAuthor(anchor, books)
		log.Printf("[series] author shelf book_id=%d author=%q books=%d", book.ID, anchor.Author, len(proposals))
		writeSeriesProposals(w, book.ID, proposals)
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
		// Wikidata often knows the series but only part of it: the Safehold
		// item lists four volumes of ten. The article it links to lists them
		// all, in order, which is why a search engine answers this question
		// better than we did.
		source := "wikidata"
		if article, aerr := wikipediaArticleFor(client, ws.ID); aerr == nil && article != "" {
			if titles, werr := wikipediaSeriesVolumes(client, article); werr == nil && len(titles) > len(entries) {
				entries = mergeWikipediaVolumes(entries, titles)
				source = "wikidata+wikipedia"
			} else if werr != nil {
				log.Printf("[series] wikipedia volumes error series=%s article=%q err=%v", ws.ID, article, werr)
			}
		}

		matched := matchSeriesEntries(entries, books, anchor, ws.BookID)
		proposals = append(proposals, seriesProposal{
			ID: ws.ID, Name: ws.Name, Entries: entries, Matched: matched,
			AuthorVerified: ws.AuthorVerified, Source: source,
		})
	}
	// The series this book already records, with every library book that
	// records the same one.
	//
	// Asked for the books in a series, telling someone "Wikidata lists no
	// series for this title and author" when the series is written on the
	// book in front of them is a poor answer. The shelf is already known; it
	// just was not being shown.
	for _, p := range seriesProposalFromLibrary(anchor, books) {
		if _, ok := seenSeries[p.ID]; ok {
			continue
		}
		if nameAlreadyProposed(proposals, p.Name) {
			continue
		}
		seenSeries[p.ID] = struct{}{}
		proposals = append(proposals, p)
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

	// Last of all -- after every source that might actually know the answer --
	// every book by this author, so a series no source knows can still be
	// defined by hand.
	//
	// The order matters: this proposal is the longest and the least informed,
	// and it was being offered before the filename source. Asking for the
	// series of Blood Test put 50 unnumbered Kellerman books in front of the
	// 36-volume Alex Delaware shelf that was sitting right behind it.
	//
	// Some series are not in any database. "Star Kingdom" is a spinoff of
	// Honor Harrington set in the Honorverse; Wikidata has no item for it at
	// all, and the only series it offers for A Beautiful Friendship is the
	// whole Honorverse -- four sub-series and a dozen loose novels. Rather
	// than dress that up as an answer, hand over the author's shelf: the name
	// box and the index boxes are already editable, so naming the series and
	// ticking four books is a thirty-second job.
	if len(proposals) == 0 {
		for _, p := range seriesProposalFromAuthor(anchor, books) {
			if _, ok := seenSeries[p.ID]; !ok {
				seenSeries[p.ID] = struct{}{}
				proposals = append(proposals, p)
			}
		}
	}

	verifiedCount := 0
	for _, p := range proposals {
		if p.AuthorVerified {
			verifiedCount++
		}
	}
	log.Printf("[series] lookup book_id=%d title=%q author=%q series=%d verified=%d",
		book.ID, anchor.Title, anchor.Author, len(proposals), verifiedCount)

	writeSeriesProposals(w, book.ID, proposals)
}

func writeSeriesProposals(w http.ResponseWriter, bookID int, proposals []seriesProposal) {
	if proposals == nil {
		proposals = []seriesProposal{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		BookID int              `json:"book_id"`
		Series []seriesProposal `json:"series"`
	}{BookID: bookID, Series: proposals})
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
