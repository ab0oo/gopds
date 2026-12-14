/* SPDX-License-Identifier: MIT */

package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/ab0oo/gopds/internal/database"
)

// fakeWikidata answers the search and SPARQL endpoints with recorded shapes, so
// the lookup's rules can be tested without the live service.
type fakeWikidata struct {
	searchIDs []string
	rows      []map[string]string
	queries   []string
}

func (f *fakeWikidata) start(t *testing.T) {
	t.Helper()
	prevS, prevA := wikidataSPARQLBase, wikidataAPIBase
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.RawQuery, "wbsearchentities") {
			out := map[string]any{"search": []map[string]string{}}
			hits := make([]map[string]string, 0, len(f.searchIDs))
			for _, id := range f.searchIDs {
				hits = append(hits, map[string]string{"id": id})
			}
			out["search"] = hits
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		q, _ := url.QueryUnescape(r.URL.Query().Get("query"))
		f.queries = append(f.queries, q)
		bindings := make([]map[string]map[string]string, 0, len(f.rows))
		for _, row := range f.rows {
			b := map[string]map[string]string{}
			for k, v := range row {
				b[k] = map[string]string{"value": v}
			}
			bindings = append(bindings, b)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": map[string]any{"bindings": bindings},
		})
	}))
	wikidataSPARQLBase, wikidataAPIBase = srv.URL, srv.URL
	t.Cleanup(func() {
		srv.Close()
		wikidataSPARQLBase, wikidataAPIBase = prevS, prevA
	})
}

// David Weber's Safehold, exactly as Wikidata records it: the books carry no
// P179 at all, and the series item lists them with P527. Asking only for P179
// -- which is all the lookup used to do -- found nothing, so neither Off
// Armageddon Reef nor By Schism Rent Asunder could be linked to a series that
// is right there.
func TestSafeholdIsFoundThroughTheSeriesSideOfTheLink(t *testing.T) {
	f := &fakeWikidata{
		searchIDs: []string{"Q2937153"},
		rows: []map[string]string{{
			"book": "Q2937153", "series": "Q7398571", "seriesLabel": "Safehold",
			"authorLabel": "David Weber", "bookSeries": "true",
		}},
	}
	f.start(t)

	got, err := findWikidataSeries(http.DefaultClient, "Off Armageddon Reef", "David Weber")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d series; want Safehold", len(got))
	}
	if got[0].Name != "Safehold" || !got[0].AuthorVerified {
		t.Errorf("got %+v; want Safehold with the author confirmed", got[0])
	}

	// Both directions must actually be asked for, or this passes for the
	// wrong reason the moment the query is edited.
	joined := strings.Join(f.queries, "\n")
	for _, want := range []string{"wdt:P179", "wdt:P527", "UNION"} {
		if !strings.Contains(joined, want) {
			t.Errorf("the membership query does not mention %s:\n%s", want, joined)
		}
	}
}

// A title search returns whatever shares the name. "Total Recall" came back as
// eleven television seasons and "Bones" as a skeleton, a bouillon and a level
// of the Backrooms -- each offered as a suggestion because no author was
// recorded either way, which the old code treated as permission.
func TestTelevisionSeasonsAreNotOfferedAsBookSeries(t *testing.T) {
	f := &fakeWikidata{
		searchIDs: []string{"Q1"},
		rows: []map[string]string{
			{"book": "Q1", "series": "Q2", "seriesLabel": "JAG, season 3", "bookSeries": "false"},
			{"book": "Q1", "series": "Q3", "seriesLabel": "Crossing Jordan, season 5", "bookSeries": "false"},
			{"book": "Q1", "series": "Q4", "seriesLabel": "skeleton", "bookSeries": "false"},
		},
	}
	f.start(t)

	got, err := findWikidataSeries(http.DefaultClient, "Total Recall", "Philip K. Dick")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("offered %d non-book series: %+v", len(got), got)
	}
}

// But a real book series with nobody named is still worth offering -- flagged,
// not hidden.
func TestAnUnattributedBookSeriesIsOfferedAsUnverified(t *testing.T) {
	f := &fakeWikidata{
		searchIDs: []string{"Q10"},
		rows: []map[string]string{
			{"book": "Q10", "series": "Q11", "seriesLabel": "The Belgariad", "bookSeries": "true"},
		},
	}
	f.start(t)
	got, err := findWikidataSeries(http.DefaultClient, "Enchanters' End Game", "David Eddings")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d; want the series offered", len(got))
	}
	if got[0].AuthorVerified {
		t.Error("nobody is named, so it must not claim the author is confirmed")
	}
}

// An author who disagrees is still a rejection, book series or not.
func TestADisagreeingAuthorIsStillRejected(t *testing.T) {
	f := &fakeWikidata{
		searchIDs: []string{"Q20"},
		rows: []map[string]string{
			{"book": "Q20", "series": "Q21", "seriesLabel": "Someone Else's Saga",
				"authorLabel": "Brandon Sanderson", "bookSeries": "true"},
		},
	}
	f.start(t)
	got, err := findWikidataSeries(http.DefaultClient, "Storm Front", "Jim Butcher")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("offered a series whose recorded author is someone else: %+v", got)
	}
}

// An author recorded on the SERIES counts, not only one on the book. Safehold
// names David Weber on the series item too, and plenty of series items are the
// only place the author appears.
func TestAnAuthorOnTheSeriesItemConfirmsTheMatch(t *testing.T) {
	f := &fakeWikidata{
		searchIDs: []string{"Q30"},
		rows: []map[string]string{
			{"book": "Q30", "series": "Q31", "seriesLabel": "Safehold",
				"seriesAuthorLabel": "David Weber", "bookSeries": "true"},
		},
	}
	f.start(t)
	got, err := findWikidataSeries(http.DefaultClient, "A Mighty Fortress", "David Weber")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got[0].AuthorVerified {
		t.Fatalf("got %+v; want the series confirmed by the author on the series item", got)
	}
}

// The volume list has to read the series side too, and take the ordinal from
// whichever statement carries it. Safehold's ordinals are qualifiers on the
// series' P527 statements, not on the books.
func TestVolumeOrdinalsComeFromEitherStatement(t *testing.T) {
	f := &fakeWikidata{
		rows: []map[string]string{
			{"m": "Q2937153", "mLabel": "Off Armageddon Reef", "ord": "1"},
			{"m": "Q3201721", "mLabel": "By Schism Rent Asunder", "ord": "2"},
			{"m": "Q3576606", "mLabel": "By Heresies Distressed", "ord": "3"},
			{"m": "Q4658242", "mLabel": "A Mighty Fortress", "ord": "4"},
		},
	}
	f.start(t)
	entries, err := fetchWikidataSeriesEntries(http.DefaultClient, "Q7398571")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 4 {
		t.Fatalf("got %d volumes; want 4", len(entries))
	}
	for i, want := range []string{"Off Armageddon Reef", "By Schism Rent Asunder", "By Heresies Distressed", "A Mighty Fortress"} {
		if entries[i].Title != want {
			t.Errorf("volume %d = %q; want %q (reading order)", i+1, entries[i].Title, want)
		}
	}
	joined := strings.Join(f.queries, "\n")
	for _, want := range []string{"p:P179", "p:P527", "pq:P1545"} {
		if !strings.Contains(joined, want) {
			t.Errorf("the volume query does not mention %s:\n%s", want, joined)
		}
	}
}

// The local half of the lookup: a series read out of the books' own names,
// gathering the whole shelf rather than one book.
//
// Wikidata has nothing for most books -- 31 of a 42-book sample -- while 171
// books in that same library name their series in the filename. A lookup that
// ignores that is leaving the easiest answers on the floor.
func TestSeriesProposalsFromNamesGathersTheShelf(t *testing.T) {
	books := []database.Book{
		{ID: 1, Title: "Lucky Universe", Author: "Joshua James",
			Path: "/books/Joshua James/Joshua James - [Lucky's Marines 01] - Lucky Universe (epub).epub"},
		{ID: 2, Title: "Lucky Strike", Author: "Joshua James",
			Path: "/books/Joshua James/Joshua James - [Lucky's Marines 03] - Lucky Strike (epub).epub"},
		{ID: 3, Title: "Lucky Shot", Author: "Joshua James",
			Path: "/books/Joshua James/Joshua James - [Lucky's Marines 02] - Lucky Shot (epub).epub"},
		{ID: 4, Title: "Something Else", Author: "Joshua James",
			Path: "/books/Joshua James/Joshua James - Something Else.epub"},
		{ID: 5, Title: "Survival", Author: "Russell Blake",
			Path: "/books/Russell Blake/Russell Blake - [Jet 08] - Survival (epub).epub"},
	}

	got := seriesProposalsFromNames(books[0], books)
	if len(got) == 0 {
		t.Fatal("no proposal from a filename that names a series")
	}
	p := got[0]
	if p.Name != "Lucky's Marines" {
		t.Errorf("series = %q; want Lucky's Marines", p.Name)
	}
	if p.Source != "filename" {
		t.Errorf("source = %q; a caller must be able to tell this from a Wikidata match", p.Source)
	}
	if p.AuthorVerified {
		t.Error("a naming convention is not an author record; it must not claim verification")
	}
	if len(p.Entries) != 3 {
		t.Fatalf("got %d volumes; want the three Lucky's Marines books and nothing else", len(p.Entries))
	}
	for i, want := range []struct {
		title string
		index string
	}{{"Lucky Universe", "1"}, {"Lucky Shot", "2"}, {"Lucky Strike", "3"}} {
		if p.Entries[i].Title != want.title || p.Entries[i].Index != want.index {
			t.Errorf("volume %d = %q #%q; want %q #%q -- reading order, not file order",
				i+1, p.Entries[i].Title, p.Entries[i].Index, want.title, want.index)
		}
		if len(p.Entries[i].Matches) != 1 {
			t.Errorf("volume %d has %d local matches; want exactly the book it came from", i+1, len(p.Entries[i].Matches))
		}
	}

	// A book whose name says nothing gets no proposal, rather than being
	// attached to whatever shelf is nearby.
	if got := seriesProposalsFromNames(books[3], books); len(got) != 0 {
		t.Errorf("proposed %+v for a book whose name names no series", got)
	}
}

// Wikidata knows the series but often only part of it: the Safehold item lists
// four volumes of ten, which is why a search engine answered "Safehold books
// in order" better than this lookup did. The article Wikidata links to lists
// them all, in a section called Volumes.
func TestWikipediaVolumesFillInWhatWikidataLacks(t *testing.T) {
	// The Volumes section of the Safehold article, as it reads.
	const volumes = `=== Volumes ===
* ''[[Off Armageddon Reef]]'' (2007)
* ''[[By Schism Rent Asunder]]'' (2008)
* ''[[By Heresies Distressed]]'' (2009)
* ''[[A Mighty Fortress (novel)|A Mighty Fortress]]'' (2010)
* ''[[How Firm a Foundation (novel)|How Firm a Foundation]]'' (2011)
* ''[[Midst Toil and Tribulation]]'' (2012)
* ''Like a Mighty Army'' (2014)
* ''[[Hell's Foundations Quiver]]'' (2015)
* ''At the Sign of Triumph'' (2016)
* ''Through Fiery Trials'' (2019)
`
	got := volumeTitlesFromWikitext(volumes)
	want := []string{
		"Off Armageddon Reef", "By Schism Rent Asunder", "By Heresies Distressed",
		"A Mighty Fortress", "How Firm a Foundation", "Midst Toil and Tribulation",
		"Like a Mighty Army", "Hell's Foundations Quiver", "At the Sign of Triumph",
		"Through Fiery Trials",
	}
	if len(got) != len(want) {
		t.Fatalf("read %d volumes, want %d:\n%v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("volume %d = %q; want %q", i+1, got[i], want[i])
		}
	}
}

// A title with an apostrophe must survive. The first version of the pattern
// excluded quotes from the captured text, so "Hell's Foundations Quiver" --
// one of the ten -- was silently dropped and the series came back with nine.
func TestAVolumeTitleWithAnApostropheIsRead(t *testing.T) {
	got := volumeTitlesFromWikitext("* ''[[Hell's Foundations Quiver]]'' (2015)\n")
	if len(got) != 1 || got[0] != "Hell's Foundations Quiver" {
		t.Fatalf("got %v; want the one title with its apostrophe", got)
	}
}

// The article is the fuller list; Wikidata is the structured one. Merging
// keeps each volume's item id, so the anchor book still pins to its own
// volume, and numbers them continuously from the article's order rather than
// leaving six blanks after the fourth book.
func TestMergeKeepsWikidataIDsAndTakesTheArticleOrder(t *testing.T) {
	known := []seriesEntry{
		{ID: "Q2937153", Title: "Off Armageddon Reef", Index: "1"},
		{ID: "Q3201721", Title: "By Schism Rent Asunder", Index: "2"},
		{ID: "Q4658242", Title: "A Mighty Fortress", Index: "4"},
	}
	titles := []string{
		"Off Armageddon Reef", "By Schism Rent Asunder", "By Heresies Distressed",
		"A Mighty Fortress", "How Firm a Foundation",
	}
	got := mergeWikipediaVolumes(known, titles)
	if len(got) != 5 {
		t.Fatalf("got %d volumes; want all five", len(got))
	}
	for i, want := range titles {
		if got[i].Title != want {
			t.Errorf("volume %d = %q; want %q (article order)", i+1, got[i].Title, want)
		}
		if got[i].Index != strconv.Itoa(i+1) {
			t.Errorf("volume %q has index %q; want %d (continuous)", got[i].Title, got[i].Index, i+1)
		}
	}
	if got[0].ID != "Q2937153" || got[3].ID != "Q4658242" {
		t.Error("a volume lost the Wikidata id it had, so the anchor book can no longer pin to it")
	}
	if got[2].ID != "" || got[4].ID != "" {
		t.Error("a volume Wikidata never listed was given an id")
	}
}

// A volume Wikidata listed that the article does not mention is still a
// volume. Dropping it would make the answer less complete, not more.
func TestMergeKeepsAVolumeTheArticleOmits(t *testing.T) {
	known := []seriesEntry{{ID: "Q1", Title: "An Omitted Novella", Index: "2.5"}}
	got := mergeWikipediaVolumes(known, []string{"Book One", "Book Two"})
	var found bool
	for _, e := range got {
		if e.Title == "An Omitted Novella" {
			found = true
		}
	}
	if !found {
		t.Errorf("the merge dropped a volume Wikidata knew about: %+v", got)
	}
}

// The editor's author box holds the whole contributor list, so the lookup is
// handed "David Weber; Timothy Zahn" and compared it whole against Wikidata's
// "David Weber". It matched nothing, and every co-authored book -- 588 in a
// 3,836-book library -- silently returned no series. A Call to Duty is book
// one of Manticore Ascendant and Wikidata says so plainly.
func TestAContributorListStillMatchesOneAuthor(t *testing.T) {
	for _, c := range []struct {
		local, remote string
		want          bool
	}{
		{"David Weber; Timothy Zahn", "David Weber", true},
		{"David Weber; Timothy Zahn", "Timothy Zahn", true},
		{"Caroline Peckham; Susanne Valenti", "Susanne Valenti", true},
		{"David Weber & Timothy Zahn", "David Weber", true},
		{"David Weber and Timothy Zahn", "Timothy Zahn", true},
		{"David Weber", "David Weber; Timothy Zahn", true},
		{"Kellerman, Jonathan", "Jonathan Kellerman", true},
		// A comma is not a separator: that is one person, reversed.
		{"Kellerman, Jonathan", "Jonathan Kellerman", true},
		// And a genuine mismatch is still a mismatch.
		{"David Weber; Timothy Zahn", "Brandon Sanderson", false},
		{"", "David Weber", false},
		{"David Weber", "", false},
	} {
		if got := sameAuthor(c.local, c.remote); got != c.want {
			t.Errorf("sameAuthor(%q, %q) = %v; want %v", c.local, c.remote, got, c.want)
		}
	}
}

// Asked for the books in a series, answering "Wikidata lists no series" when
// the series is written on the book in front of you is a poor answer. The
// shelf is in the catalogue already.
func TestTheSeriesAlreadyRecordedIsOffered(t *testing.T) {
	books := []database.Book{
		{ID: 950, Title: "A Call to Duty", Author: "David Weber", Series: "Manticore Ascendant", SeriesIndex: "1.0"},
		{ID: 949, Title: "A Call to Arms", Author: "David Weber", Series: "Manticore Ascendant", SeriesIndex: "2"},
		{ID: 952, Title: "A Call to Vengeance", Author: "David Weber", Series: "Manticore Ascendant", SeriesIndex: "3"},
		{ID: 951, Title: "A Call to Insurrection", Author: "David Weber"},
		{ID: 1, Title: "Something Else", Author: "Someone", Series: "Other"},
	}
	got := seriesProposalFromLibrary(books[0], books)
	if len(got) != 1 {
		t.Fatalf("got %d proposals; want the shelf this book is on", len(got))
	}
	p := got[0]
	if p.Name != "Manticore Ascendant" || p.Source != "library" {
		t.Errorf("got name=%q source=%q", p.Name, p.Source)
	}
	if len(p.Entries) != 3 {
		t.Fatalf("got %d volumes; want the three books that record this series", len(p.Entries))
	}
	for i, want := range []string{"A Call to Duty", "A Call to Arms", "A Call to Vengeance"} {
		if p.Entries[i].Title != want {
			t.Errorf("volume %d = %q; want %q, ordered by the index already recorded", i+1, p.Entries[i].Title, want)
		}
	}

	// A book with no series recorded gets nothing from this source.
	if got := seriesProposalFromLibrary(books[3], books); len(got) != 0 {
		t.Errorf("proposed %+v for a book with no series recorded", got)
	}

	// And it is not offered when another source already covers that shelf:
	// those know about volumes the library does not have.
	existing := []seriesProposal{{Name: "Manticore Ascendant", Source: "wikidata"}}
	if !nameAlreadyProposed(existing, "Manticore Ascendant") {
		t.Error("the same shelf would be offered twice")
	}
}

// A series can contain other series. Honorverse lists Honor Harrington (28
// parts), Manticore Ascendant (8), Wages of Sin and Beginnings alongside a
// dozen individual novels, so asking for its volumes produced a list in which
// four entries were shelves rather than books.
func TestASubSeriesIsNotListedAsAVolume(t *testing.T) {
	f := &fakeWikidata{
		rows: []map[string]string{
			{"m": "Q1", "mLabel": "Cycle Honor Harrington", "isSeries": "true"},
			{"m": "Q2", "mLabel": "Manticore Ascendant", "isSeries": "true"},
			{"m": "Q3", "mLabel": "A Beautiful Friendship", "isSeries": "false"},
			{"m": "Q4", "mLabel": "Fire Season", "isSeries": "false"},
		},
	}
	f.start(t)
	entries, err := fetchWikidataSeriesEntries(http.DefaultClient, "Q1079141")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("got %d volumes: %+v -- sub-series must not be listed as books", len(entries), entries)
	}
	for _, e := range entries {
		if e.Title == "Manticore Ascendant" || e.Title == "Cycle Honor Harrington" {
			t.Errorf("%q is a shelf, not a book", e.Title)
		}
	}
	if !strings.Contains(strings.Join(f.queries, "\n"), "?isSeries") {
		t.Error("the volume query does not ask whether a member is itself a series")
	}
}

// A book in both a sub-series and the universe around it belongs, usefully, to
// the sub-series. The containing series is four sub-series and a dozen loose
// novels, which is not a reading order.
func TestTheNarrowestSeriesWins(t *testing.T) {
	f := &fakeWikidata{
		searchIDs: []string{"Q65766594"},
		rows: []map[string]string{
			{"book": "Q65766594", "series": "Q1079141", "seriesLabel": "Honorverse",
				"authorLabel": "David Weber", "bookSeries": "true", "nested": "false"},
			{"book": "Q65766594", "series": "Q65766585", "seriesLabel": "Manticore Ascendant",
				"authorLabel": "David Weber", "bookSeries": "true", "nested": "true"},
		},
	}
	f.start(t)
	got, err := findWikidataSeries(http.DefaultClient, "A Call to Duty", "David Weber")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Name != "Manticore Ascendant" {
		t.Fatalf("got %+v; want only the narrower series", got)
	}
}

// Some series are in no database. Star Kingdom is a spinoff of Honor
// Harrington set in the Honorverse, and Wikidata has no item for it: the only
// series it offers for A Beautiful Friendship is the whole Honorverse. Rather
// than dress that up as an answer, hand over the author's shelf.
func TestTheAuthorsShelfIsOfferedForASeriesNoSourceKnows(t *testing.T) {
	books := []database.Book{
		{ID: 948, Title: "A Beautiful Friendship", Author: "David Weber"},
		{ID: 1, Title: "Fire Season", Author: "David Weber"},
		{ID: 2, Title: "Treecat Wars", Author: "David Weber"},
		{ID: 3, Title: "On Basilisk Station", Author: "David Weber", Series: "Honor Harrington", SeriesIndex: "1"},
		{ID: 4, Title: "Elantris", Author: "Brandon Sanderson"},
	}
	got := seriesProposalFromAuthor(books[0], books)
	if len(got) != 1 {
		t.Fatalf("got %d proposals; want the author's shelf", len(got))
	}
	p := got[0]
	if p.Source != "author" {
		t.Errorf("source = %q; the caller must be able to tell this from a real lookup", p.Source)
	}
	if len(p.Entries) != 4 {
		t.Fatalf("got %d books; want the four by this author", len(p.Entries))
	}
	for _, e := range p.Entries {
		if e.Index != "" {
			t.Errorf("%q came with index %q; the volume order is the one thing this source cannot know",
				e.Title, e.Index)
		}
		if len(e.Matches) != 1 {
			t.Errorf("%q has no library book attached", e.Title)
		}
	}
	// Someone else's book is not on this shelf.
	for _, e := range p.Entries {
		if e.Title == "Elantris" {
			t.Error("a book by another author was included")
		}
	}
	// A lone book is not a shelf worth offering.
	if got := seriesProposalFromAuthor(books[4], books); len(got) != 0 {
		t.Errorf("offered a shelf of one: %+v", got)
	}
}

// The author's whole shelf is the least informed proposal there is, so it is
// offered only when nothing else found anything -- and that means after the
// filenames have been tried, not before.
//
// It was running first. Asking for the series of Blood Test put 50 unnumbered
// Kellerman books in front of the 36-volume Alex Delaware shelf sitting right
// behind it, which is the noisiest answer winning on ordering alone.
func TestTheAuthorShelfIsOnlyOfferedWhenNothingElseKnows(t *testing.T) {
	books := []database.Book{
		{ID: 1, Title: "Blood Test", Author: "Jonathan Kellerman",
			Path: "/b/Jonathan Kellerman/Blood Test/Jonathan Kellerman - [Alex Delaware 02] - Blood Test.epub"},
		{ID: 2, Title: "Over the Edge", Author: "Jonathan Kellerman",
			Path: "/b/Jonathan Kellerman/Over the Edge/Jonathan Kellerman - [Alex Delaware 03] - Over the Edge.epub"},
		{ID: 3, Title: "Billy Straight", Author: "Jonathan Kellerman",
			Path: "/b/Jonathan Kellerman/Billy Straight/Jonathan Kellerman - Billy Straight.epub"},
	}

	// The filename source knows this shelf, so the author shelf must not be
	// what the reader is shown.
	named := seriesProposalsFromNames(books[0], books)
	if len(named) == 0 {
		t.Fatal("the filename source found nothing; the premise of this test is gone")
	}
	if named[0].Source != "filename" {
		t.Errorf("first proposal source = %q; want the filename shelf", named[0].Source)
	}

	// And it is still available on demand, for a series nothing knows.
	shelf := seriesProposalFromAuthor(books[2], books)
	if len(shelf) != 1 || shelf[0].Source != "author" {
		t.Fatalf("the author shelf is no longer reachable: %+v", shelf)
	}
	for _, e := range shelf[0].Entries {
		if e.Index != "" {
			t.Errorf("%q came numbered; the author shelf cannot know the order", e.Title)
		}
	}
}
