/* SPDX-License-Identifier: MIT */

package scanner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ab0oo/gopds/internal/database"
)

// The shape Brandon Sanderson's publisher ships, fractional position and all.
// 35 books in a 3,840-book library declare their series only this way, and it
// was read by nothing: gopds looked for Calibre's calibre:series and ignored
// the property the specification defines.
func TestEPUB3CollectionIsRead(t *testing.T) {
	for _, c := range []struct {
		name      string
		meta      string
		wantName  string
		wantIndex string
	}{
		{
			name: "series with a fractional position",
			meta: `<meta property="belongs-to-collection" id="c1">The Stormlight Archive</meta>` +
				`<meta refines="#c1" property="collection-type">series</meta>` +
				`<meta refines="#c1" property="group-position">2.5</meta>`,
			wantName: "The Stormlight Archive", wantIndex: "2.5",
		},
		{
			name: "no collection-type is still a series",
			meta: `<meta property="belongs-to-collection" id="c9">Brainships</meta>` +
				`<meta refines="#c9" property="group-position">4</meta>`,
			wantName: "Brainships", wantIndex: "4",
		},
		{
			name: "a position is optional",
			meta: `<meta property="belongs-to-collection" id="c2">Legion</meta>` +
				`<meta refines="#c2" property="collection-type">series</meta>`,
			wantName: "Legion", wantIndex: "",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := extractEPUB3Collection([]byte(c.meta))
			if got.Name != c.wantName || got.Position != c.wantIndex {
				t.Errorf("got %q #%q; want %q #%q", got.Name, got.Position, c.wantName, c.wantIndex)
			}
		})
	}
}

// A boxed set is how the books were sold, not an order to read them in.
func TestABoxedSetIsNotASeries(t *testing.T) {
	meta := []byte(`<meta property="belongs-to-collection" id="s1">Safehold Boxed Set 1</meta>` +
		`<meta refines="#s1" property="collection-type">set</meta>` +
		`<meta refines="#s1" property="group-position">1</meta>`)
	if got := extractEPUB3Collection(meta); got.Name != "" {
		t.Errorf("took %q from a collection typed as a set", got.Name)
	}
}

// A set declared alongside a real series must not hide it.
func TestASeriesWinsOverASetInTheSameFile(t *testing.T) {
	meta := []byte(`<meta property="belongs-to-collection" id="s1">Boxed Set</meta>` +
		`<meta refines="#s1" property="collection-type">set</meta>` +
		`<meta property="belongs-to-collection" id="s2">The Stormlight Archive</meta>` +
		`<meta refines="#s2" property="collection-type">series</meta>` +
		`<meta refines="#s2" property="group-position">3</meta>`)
	got := extractEPUB3Collection(meta)
	if got.Name != "The Stormlight Archive" || got.Position != "3" {
		t.Errorf("got %q #%q; want the series, not the set", got.Name, got.Position)
	}
}

// End to end. The standard field wins when both are present, because it is
// the only one gopds writes: if Calibre came first, a series this project
// wrote would be invisible the moment a stale calibre:series disagreed, and
// the edit would appear to have done nothing.
func TestSeriesReadFromEitherConvention(t *testing.T) {
	dir := t.TempDir()
	epub3 := buildEPUBWithOPF(t, dir, "epub3.epub", `<package version="3.0" unique-identifier="bid"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
<dc:title>Oathbringer</dc:title><dc:creator>Brandon Sanderson</dc:creator><dc:identifier id="bid">x</dc:identifier>
<meta property="belongs-to-collection" id="c1">The Stormlight Archive</meta>
<meta refines="#c1" property="collection-type">series</meta>
<meta refines="#c1" property="group-position">3</meta>
</metadata></package>`)
	live, err := ExtractLiveMetadata(epub3)
	if err != nil {
		t.Fatal(err)
	}
	if live.Series != "The Stormlight Archive" || live.SeriesIndex != "3" {
		t.Errorf("EPUB3 collection: got %q #%q", live.Series, live.SeriesIndex)
	}

	both := buildEPUBWithOPF(t, dir, "both.epub", `<package version="3.0" unique-identifier="bid"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
<dc:title>Edgedancer</dc:title><dc:creator>Brandon Sanderson</dc:creator><dc:identifier id="bid">y</dc:identifier>
<meta name="calibre:series" content="Stormlight (curated)"/>
<meta name="calibre:series_index" content="2.5"/>
<meta property="belongs-to-collection" id="c1">The Stormlight Archive</meta>
<meta refines="#c1" property="group-position">2</meta>
</metadata></package>`)
	live, err = ExtractLiveMetadata(both)
	if err != nil {
		t.Fatal(err)
	}
	if live.Series != "The Stormlight Archive" || live.SeriesIndex != "2" {
		t.Errorf("with both present: got %q #%q; want the EPUB3 collection, which is what gopds writes",
			live.Series, live.SeriesIndex)
	}

	// Calibre-only books are unaffected: 847 books in one library carry those
	// fields and nothing else, and they must keep working.
	calibreOnly := buildEPUBWithOPF(t, dir, "calibre.epub", `<package version="2.0" unique-identifier="bid"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
<dc:title>Question Quest</dc:title><dc:creator>Piers Anthony</dc:creator><dc:identifier id="bid">z</dc:identifier>
<meta name="calibre:series" content="Xanth"/>
<meta name="calibre:series_index" content="14"/>
</metadata></package>`)
	live, err = ExtractLiveMetadata(calibreOnly)
	if err != nil {
		t.Fatal(err)
	}
	if live.Series != "Xanth" || live.SeriesIndex != "14" {
		t.Errorf("calibre-only book: got %q #%q; want Xanth #14 -- those fields are still read",
			live.Series, live.SeriesIndex)
	}
	_ = filepath.Base(both)
}

// EPUB 3 expresses a subtitle as a second dc:title, and says which is which.
// Decoding a repeated element into one string keeps the last, so the
// catalogue showed "An Alex Delaware Novel" for every Alex Delaware book and
// "A Novel" for a shelf of Danielle Steel: 102 of the 103 books in a
// 3,840-book library with more than one dc:title had the wrong title. It fed
// the series lookup and the metadata search too, so neither could find
// anything for them.
func TestPrimaryTitlePrefersTheMainTitle(t *testing.T) {
	for _, c := range []struct {
		name string
		meta string
		want string
	}{
		{
			name: "the main title is not the last element",
			meta: `<dc:title id="maintitle">City of the Dead</dc:title>` +
				`<dc:title id="subtitle">An Alex Delaware Novel</dc:title>` +
				`<meta property="title-type" refines="#maintitle">main</meta>` +
				`<meta property="title-type" refines="#subtitle">subtitle</meta>`,
			want: "City of the Dead",
		},
		{
			name: "the main title is not the first element either",
			meta: `<dc:title id="sub">A Novel</dc:title>` +
				`<dc:title id="main">Finding Ashley</dc:title>` +
				`<meta refines="#main" property="title-type">main</meta>` +
				`<meta refines="#sub" property="title-type">subtitle</meta>`,
			want: "Finding Ashley",
		},
		{
			name: "with no refinement, the first element is primary",
			meta: `<dc:title>Skyward Flight: the Collection</dc:title>` +
				`<dc:title>Sunreach, ReDawn, Evershore</dc:title>`,
			want: "Skyward Flight: the Collection",
		},
		{
			name: "a single title is simply the title",
			meta: `<dc:title>Deception: An Alex Delaware Novel</dc:title>`,
			want: "Deception: An Alex Delaware Novel",
		},
		{
			name: "no dc: prefix",
			meta: `<title>Dune</title>`,
			want: "Dune",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := primaryTitle([]byte(c.meta)); got != c.want {
				t.Errorf("primaryTitle = %q; want %q", got, c.want)
			}
		})
	}
}

// Both read paths must agree, or the editor shows one title and the catalogue
// another -- which is how this was noticed.
func TestBothReadPathsAgreeOnTheTitle(t *testing.T) {
	dir := t.TempDir()
	path := buildEPUBWithOPF(t, dir, "book.epub", `<package version="3.0" unique-identifier="bid"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
<dc:title id="maintitle">City of the Dead</dc:title>
<dc:title id="subtitle">An Alex Delaware Novel</dc:title>
<meta property="title-type" refines="#maintitle">main</meta>
<meta property="title-type" refines="#subtitle">subtitle</meta>
<dc:creator>Jonathan Kellerman</dc:creator>
<dc:identifier id="bid">x</dc:identifier>
</metadata></package>`)

	live, err := ExtractLiveMetadata(path)
	if err != nil {
		t.Fatal(err)
	}
	if live.Title != "City of the Dead" {
		t.Errorf("the editor would show %q", live.Title)
	}

	opf, err := ExtractMetadata(path)
	if err != nil {
		t.Fatal(err)
	}
	if opf.Title != "City of the Dead" {
		t.Errorf("the catalogue would show %q", opf.Title)
	}
	if live.Title != opf.Title {
		t.Errorf("the two read paths disagree: %q vs %q", live.Title, opf.Title)
	}
}

// The two readers must agree about the series.
//
// This checks the readers, not the shelf: ExtractMetadata's fields are set
// whether or not the indexer uses them, so it passed against the very indexer
// it was written to catch. TestAScanRecordsTheSeriesTheBookDeclares scans a
// library into a database and reads the row back, which is the one that
// actually fails when the catalogue disagrees with the editor.
//
// The live reader was changed to prefer the EPUB 3 collection -- the only
// field gopds writes -- and the indexer was not: it read
// <meta name="calibre:series"> straight off the parsed OPF. So a series
// written through the editor never reached the catalogue on a book with no
// Calibre field, and was overridden by a stale Calibre value on a book that
// had one. Four Star Kingdom books were in that state: the files said Star
// Kingdom, the shelf said nothing, and one said "The Star Kingdom Series"
// from years earlier.
func TestTheCatalogueAndTheEditorAgreeOnTheSeries(t *testing.T) {
	dir := t.TempDir()

	t.Run("a collection and no calibre field", func(t *testing.T) {
		path := buildEPUBWithOPF(t, dir, "no-calibre.epub", `<package version="3.0" unique-identifier="bid"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
<dc:title>A Beautiful Friendship</dc:title><dc:creator>David Weber</dc:creator><dc:identifier id="bid">a</dc:identifier>
<meta name="calibre:series_index" content="1"/>
<meta property="belongs-to-collection" id="c1">Star Kingdom</meta>
<meta refines="#c1" property="collection-type">series</meta>
<meta refines="#c1" property="group-position">1.0</meta>
</metadata></package>`)
		assertSeriesAgrees(t, path, "Star Kingdom", "1.0")
	})

	t.Run("a collection alongside a stale calibre field", func(t *testing.T) {
		path := buildEPUBWithOPF(t, dir, "stale-calibre.epub", `<package version="3.0" unique-identifier="bid"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
<dc:title>Fire Season</dc:title><dc:creator>David Weber</dc:creator><dc:identifier id="bid">b</dc:identifier>
<meta name="calibre:series" content="The Star Kingdom Series"/>
<meta name="calibre:series_index" content="2"/>
<meta property="belongs-to-collection" id="c1">Star Kingdom</meta>
<meta refines="#c1" property="collection-type">series</meta>
<meta refines="#c1" property="group-position">2.0</meta>
</metadata></package>`)
		assertSeriesAgrees(t, path, "Star Kingdom", "2.0")
	})

	t.Run("calibre only is still read", func(t *testing.T) {
		path := buildEPUBWithOPF(t, dir, "calibre-only.epub", `<package version="2.0" unique-identifier="bid"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
<dc:title>Question Quest</dc:title><dc:creator>Piers Anthony</dc:creator><dc:identifier id="bid">c</dc:identifier>
<meta name="calibre:series" content="Xanth"/>
<meta name="calibre:series_index" content="14"/>
</metadata></package>`)
		assertSeriesAgrees(t, path, "Xanth", "14")
	})
}

func assertSeriesAgrees(t *testing.T, path, wantName, wantIndex string) {
	t.Helper()
	live, err := ExtractLiveMetadata(path)
	if err != nil {
		t.Fatal(err)
	}
	if live.Series != wantName || live.SeriesIndex != wantIndex {
		t.Errorf("the editor shows %q #%q; want %q #%q", live.Series, live.SeriesIndex, wantName, wantIndex)
	}
	opf, err := ExtractMetadata(path)
	if err != nil {
		t.Fatal(err)
	}
	if opf.Series != wantName || opf.SeriesIndex != wantIndex {
		t.Errorf("the catalogue would record %q #%q; want %q #%q", opf.Series, opf.SeriesIndex, wantName, wantIndex)
	}
	if opf.Series != live.Series || opf.SeriesIndex != live.SeriesIndex {
		t.Errorf("the two read paths disagree: %q #%q vs %q #%q",
			opf.Series, opf.SeriesIndex, live.Series, live.SeriesIndex)
	}
}

// And the catalogue row itself, after a real scan.
//
// The previous test asserted ExtractMetadata's fields, which the indexer does
// not have to use -- it passed against the very indexer it was meant to
// catch. This one scans a library into a database and reads the row back,
// which is what the shelf actually shows.
func TestAScanRecordsTheSeriesTheBookDeclares(t *testing.T) {
	root := t.TempDir()
	write := func(dir, name, meta string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		buildEPUBWithOPF(t, filepath.Join(root, dir), name,
			`<package version="3.0" unique-identifier="bid"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/">`+
				meta+`<dc:creator>David Weber</dc:creator><dc:identifier id="bid">`+name+`</dc:identifier></metadata></package>`)
	}

	// The shape that was broken: a collection and no Calibre field at all.
	write("a", "friendship.epub", `<dc:title>A Beautiful Friendship</dc:title>`+
		`<meta name="calibre:series_index" content="1"/>`+
		`<meta property="belongs-to-collection" id="c1">Star Kingdom</meta>`+
		`<meta refines="#c1" property="collection-type">series</meta>`+
		`<meta refines="#c1" property="group-position">1.0</meta>`)
	// And the worse shape: a stale Calibre value beside the real one.
	write("b", "fire.epub", `<dc:title>Fire Season</dc:title>`+
		`<meta name="calibre:series" content="The Star Kingdom Series"/>`+
		`<meta name="calibre:series_index" content="2"/>`+
		`<meta property="belongs-to-collection" id="c1">Star Kingdom</meta>`+
		`<meta refines="#c1" property="collection-type">series</meta>`+
		`<meta refines="#c1" property="group-position">2.0</meta>`)
	// Calibre-only books must keep working.
	write("c", "xanth.epub", `<dc:title>Question Quest</dc:title>`+
		`<meta name="calibre:series" content="Xanth"/>`+
		`<meta name="calibre:series_index" content="14"/>`)

	work := t.TempDir()
	t.Chdir(work)
	db, err := database.New(filepath.Join(work, "gopds.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := New(db).Start(root); err != nil {
		t.Fatal(err)
	}
	books, errBooks := db.GetAllBooks()
	if errBooks != nil {
		t.Fatal(errBooks)
	}
	got := map[string][2]string{}
	for _, b := range books {
		got[b.Title] = [2]string{b.Series, b.SeriesIndex}
	}
	for title, want := range map[string][2]string{
		"A Beautiful Friendship": {"Star Kingdom", "1.0"},
		"Fire Season":            {"Star Kingdom", "2.0"},
		"Question Quest":         {"Xanth", "14"},
	} {
		if got[title] != want {
			t.Errorf("the shelf records %q as %q #%q; want %q #%q",
				title, got[title][0], got[title][1], want[0], want[1])
		}
	}
}
