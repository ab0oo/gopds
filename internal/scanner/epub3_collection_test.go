/* SPDX-License-Identifier: MIT */

package scanner

import (
	"path/filepath"
	"testing"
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
