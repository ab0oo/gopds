// SPDX-License-Identifier: MIT

package scanner

import (
	"strings"
	"testing"
)

// gopds writes the series as an EPUB 3.3 collection and nothing else.
//
// It used to write <meta name="calibre:series">, which is one reader's private
// convention. Calibre's fields are still read -- plenty of libraries carry
// only them -- but this project writes the standard, and it does not touch
// what it finds: a stale calibre:series stays exactly where it is, because
// what is already in someone's file is theirs.
func TestRewriteOPFSeriesWritesTheStandardAndLeavesCalibreAlone(t *testing.T) {
	const opf = `<package><metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
<dc:title>Stone of Tears</dc:title>
<dc:creator>Terry Goodkind</dc:creator>
<meta name="calibre:series" content="Old Name"/>
<meta name="calibre:series_index" content="9"/>
</metadata><manifest><item id="a" href="a.xhtml"/></manifest></package>`

	out, err := rewriteOPFSeries([]byte(opf), "The Sword of Truth", "2")
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	for _, want := range []string{
		`property="belongs-to-collection"`,
		`>The Sword of Truth</meta>`,
		`property="collection-type">series</meta>`,
		`property="group-position">2</meta>`,
		`<dc:title>Stone of Tears</dc:title>`,
		`<dc:creator>Terry Goodkind</dc:creator>`,
		`</metadata><manifest><item id="a" href="a.xhtml"/></manifest></package>`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
	// Not written, and not removed.
	for _, keep := range []string{
		`<meta name="calibre:series" content="Old Name"/>`,
		`<meta name="calibre:series_index" content="9"/>`,
	} {
		if !strings.Contains(got, keep) {
			t.Errorf("the write removed %s; Calibre's fields are left as they were:\n%s", keep, got)
		}
	}
	if strings.Contains(got, `name="calibre:series" content="The Sword of Truth"`) {
		t.Errorf("the new series was written into a Calibre field:\n%s", got)
	}

	// And the standard field is what is read back, so the edit is visible.
	if name := seriesFromMetaBlock([]byte(got)); name != "The Sword of Truth" {
		t.Errorf("series reads back as %q; the stale Calibre value is winning", name)
	}
	if idx := seriesIndexFromMetaBlock([]byte(got)); idx != "2" {
		t.Errorf("series index reads back as %q; want 2", idx)
	}
}

// A book with no series yet exercises the append path, which must not write
// over the OPF content that follows the metadata block.
func TestRewriteOPFSeriesAddsToUntaggedBook(t *testing.T) {
	const opf = `<package><metadata><dc:title>Dune</dc:title></metadata><manifest><item id="a" href="a.xhtml"/></manifest></package>`
	orig := []byte(opf)
	out, err := rewriteOPFSeries(orig, "Dune", "1")
	if err != nil {
		t.Fatal(err)
	}
	if string(orig) != opf {
		t.Errorf("input buffer was modified:\n%s", orig)
	}
	got := string(out)
	if !strings.Contains(got, `property="belongs-to-collection"`) ||
		!strings.Contains(got, `>Dune</meta>`) ||
		!strings.HasSuffix(got, `</metadata><manifest><item id="a" href="a.xhtml"/></manifest></package>`) {
		t.Errorf("unexpected output:\n%s", got)
	}
	if strings.Contains(got, "calibre:") {
		t.Errorf("a Calibre field was invented on a book that had none:\n%s", got)
	}
}

// An existing collection is updated in place and keeps its id, because
// <meta refines="#id"> points at it. Moving it would dangle every refinement
// the publisher set.
func TestRewriteOPFSeriesKeepsTheCollectionID(t *testing.T) {
	const opf = `<package><metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
<dc:title>Oathbringer</dc:title>
<meta property="belongs-to-collection" id="pub-collection">The Stormlight Archive</meta>
<meta refines="#pub-collection" property="collection-type">series</meta>
<meta refines="#pub-collection" property="group-position">3</meta>
</metadata></package>`
	out, err := rewriteOPFSeries([]byte(opf), "The Stormlight Archive", "4")
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	if strings.Count(got, "belongs-to-collection") != 1 {
		t.Errorf("a second collection was added instead of updating the one there:\n%s", got)
	}
	if !strings.Contains(got, `id="pub-collection"`) {
		t.Errorf("the collection lost its id, dangling its refinements:\n%s", got)
	}
	if !strings.Contains(got, `property="group-position">4</meta>`) {
		t.Errorf("the position was not updated:\n%s", got)
	}
	if strings.Contains(got, `>3</meta>`) {
		t.Errorf("the old position survived:\n%s", got)
	}
}

// Clearing takes the collection and its refinements away together, so nothing
// is left refining an element that is gone.
func TestRewriteOPFSeriesClearsCollectionAndRefinements(t *testing.T) {
	const opf = `<package><metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
<dc:title>Elantris</dc:title>
<meta property="belongs-to-collection" id="c1">Elantris</meta>
<meta refines="#c1" property="collection-type">series</meta>
<meta refines="#c1" property="group-position">1</meta>
</metadata></package>`
	out, err := rewriteOPFSeries([]byte(opf), "", "")
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	for _, gone := range []string{"belongs-to-collection", "collection-type", "group-position", `refines="#c1"`} {
		if strings.Contains(got, gone) {
			t.Errorf("%q survived a clear:\n%s", gone, got)
		}
	}
	if !strings.Contains(got, "<dc:title>Elantris</dc:title>") {
		t.Errorf("the clear took the title with it:\n%s", got)
	}
}
