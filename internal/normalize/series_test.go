/* SPDX-License-Identifier: MIT */

package normalize

import "testing"

// Every case here is a real name from a 3,840-book library. The negatives
// matter more than the positives: a wrong series written across a shelf is
// worse than no series, and these are the names that tempt a looser parser.
func TestSeriesFromName(t *testing.T) {
	for _, c := range []struct {
		name      string
		filename  string
		title     string
		author    string
		wantName  string
		wantIndex string
	}{
		{
			name:     "bracketed series and volume",
			filename: "Joshua James - [Lucky's Marines 01] - Lucky Universe (epub)",
			title:    "Lucky Universe", author: "Joshua James",
			wantName: "Lucky's Marines", wantIndex: "1",
		},
		{
			name:     "zero-padded volume normalises",
			filename: "Russell Blake - [Jet 08] - Survival (epub)",
			title:    "Survival", author: "Russell Blake",
			wantName: "Jet", wantIndex: "8",
		},
		{
			name:     "retail noise does not reach the series name",
			filename: "David and Leigh Eddings - [The Dreamers 03] - Crystal Gorge (retail) (epub)",
			title:    "Crystal Gorge", author: "David and Leigh Eddings",
			wantName: "The Dreamers", wantIndex: "3",
		},
		{
			name:     "nested brackets take the inner series",
			filename: "Kevin J Anderson - [Saga of Seven Suns - Saga of Shadows 03] - Eternity's Mind (retail) (epub)",
			title:    "Eternity's Mind", author: "Kevin J Anderson",
			wantName: "Saga of Shadows", wantIndex: "3",
		},
		{
			name:     "parenthesised series with a dash",
			filename: "Anne McCaffrey - Dragonquest - (Dragonriders of Pern - 2) - a captivating epic",
			title:    "Dragonquest", author: "Anne McCaffrey",
			wantName: "Dragonriders of Pern", wantIndex: "2",
		},
		{
			name:     "explicit volume keyword",
			filename: "J.R.R. Tolkien - The History of Middle-earth Vol-7- The Treason of Isengard",
			title:    "The History of Middle-earth Vol-7- The Treason of Isengard", author: "J.R.R. Tolkien",
			wantName: "The History of Middle-earth", wantIndex: "7",
		},
		{
			name:     "numbered title",
			filename: "Zodiac Academy 6 - Fated Throne",
			title:    "Zodiac Academy 6: Fated Throne", author: "Caroline Peckham",
			wantName: "Zodiac Academy", wantIndex: "6",
		},
		{
			name:     "a long series is still believed",
			filename: "Anne McCaffrey - [Dragonriders of Pern 31] - Dragon's Kin",
			title:    "Dragon's Kin", author: "Anne McCaffrey",
			wantName: "Dragonriders of Pern", wantIndex: "31",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := SeriesFromName(c.title, c.filename, c.author)
			if len(got) == 0 {
				t.Fatalf("read no series from %q", c.filename)
			}
			if got[0].Name != c.wantName || got[0].Index != c.wantIndex {
				t.Errorf("got %q #%q (rule %q); want %q #%q",
					got[0].Name, got[0].Index, got[0].Rule, c.wantName, c.wantIndex)
			}
		})
	}
}

// The names that must yield nothing. Each one is real, and each one would be
// claimed by an obvious but slightly looser pattern.
func TestSeriesFromNameRefusesToGuess(t *testing.T) {
	for _, c := range []struct {
		why      string
		filename string
		title    string
		author   string
	}{
		{"a year in the title is not a volume",
			"Robert Conroy - 1920- America's Great War", "1920: America's Great War", "Robert Conroy"},
		{"a year after a word is not a volume",
			"Robert Conroy - Liberty 1784- The Second War for Independence", "Liberty 1784", "Robert Conroy"},
		{"a bare number in parentheses is not a series",
			"Devon Monk - Stone Cold (161)", "Stone Cold", "Devon Monk"},
		{"an imprint code is not a series",
			"Sandra Brown as Erin St Claire - Bittersweet Rain [SIM-76] (retail) (epub)", "Bittersweet Rain", "Sandra Brown"},
		{"a number inside a title is not a volume",
			"Roger Zelazny - 24 Views of Mt Fuji by Hokusai (epub)", "24 Views of Mt Fuji by Hokusai", "Roger Zelazny"},
		{"a plain title yields nothing",
			"Robert Conroy - 1901", "1901", "Robert Conroy"},
	} {
		t.Run(c.why, func(t *testing.T) {
			if got := SeriesFromName(c.title, c.filename, c.author); len(got) > 0 {
				t.Errorf("read %q #%q (rule %q) from %q -- it should have refused",
					got[0].Name, got[0].Index, got[0].Rule, c.filename)
			}
		})
	}
}

func TestVolumeBoundsAndNormalisation(t *testing.T) {
	if !plausibleVolume("1") || !plausibleVolume("31") || !plausibleVolume("2.5") {
		t.Error("a real volume was rejected")
	}
	if plausibleVolume("0") || plausibleVolume("1784") || plausibleVolume("151") {
		t.Error("a year or an absurd volume was accepted")
	}
	if got := normalizeVolume("03"); got != "3" {
		t.Errorf("normalizeVolume(03) = %q; want 3", got)
	}
	if got := normalizeVolume("2.5"); got != "2.5" {
		t.Errorf("normalizeVolume(2.5) = %q; want 2.5", got)
	}
}

// "<title>: <series>: Book One" -- 28 books in the library name their series
// only this way, with the number spelled out.
func TestSeriesBeforeAnExplicitBookNumber(t *testing.T) {
	for _, c := range []struct {
		title     string
		wantName  string
		wantIndex string
	}{
		{"Earthbound Dungeon: Dungeon on Earth: Book One", "Dungeon on Earth", "1"},
		{"Fleet Mage: Star Sorceress: Book Three", "Star Sorceress", "3"},
		{"Lucky Universe: Lucky's Marines | Book One", "Lucky's Marines", "1"},
		{"Something: A Series: Book 4", "A Series", "4"},
	} {
		got := SeriesFromName(c.title, "", "")
		if len(got) == 0 {
			t.Errorf("%q yielded nothing", c.title)
			continue
		}
		if got[0].Name != c.wantName || got[0].Index != c.wantIndex {
			t.Errorf("%q -> %q #%q; want %q #%q", c.title, got[0].Name, got[0].Index, c.wantName, c.wantIndex)
		}
	}

	// A colon and the word "book" are not enough on their own.
	for _, s := range []string{
		"The Book Thief: A Novel",
		"Dune: The Graphic Novel",
		"Writing: Notes on the Book Trade",
	} {
		if got := SeriesFromName(s, "", ""); len(got) > 0 {
			t.Errorf("%q -> %q #%q; it should have refused", s, got[0].Name, got[0].Index)
		}
	}
}

// A scene-release name has no delimiter between the title and the series:
//
//	Jonathan.Kellerman.City.Of.The.Dead.Alex.Delaware.37.2022.RETAIL.EPUB
//
// It is only readable because the title and author are known, so the series
// is what remains after subtracting them. 16 books in one library are named
// this way, and a split that guessed instead produced "Kellerman Bones Alex
// Delaware".
func TestSeriesFromDotSeparatedReleaseName(t *testing.T) {
	for _, c := range []struct {
		filename  string
		title     string
		author    string
		wantName  string
		wantIndex string
	}{
		{"Jonathan.Kellerman.City.Of.The.Dead.Alex.Delaware.37.2022.RETAIL.EPUB.eBook-NODE",
			"City of the Dead", "Jonathan Kellerman", "Alex Delaware", "37"},
		{"Jonathan.Kellerman.Bones.Alex.Delaware.23.2008.RETAIL.EPUB.eBook-CT",
			"Bones", "Jonathan Kellerman", "Alex Delaware", "23"},
		{"John.Scalzi-The.Collapsing.Empire.The.Interdependency.1.2017.RETAIL.EPUB",
			"The Collapsing Empire", "John Scalzi", "The Interdependency", "1"},
	} {
		got := SeriesFromName(c.title, c.filename, c.author)
		if len(got) == 0 {
			t.Errorf("%q yielded nothing", c.filename)
			continue
		}
		if got[0].Name != c.wantName || got[0].Index != c.wantIndex {
			t.Errorf("%q -> %q #%q; want %q #%q", c.filename, got[0].Name, got[0].Index, c.wantName, c.wantIndex)
		}
	}

	// Without the title to subtract, nothing is proposed rather than a guess.
	if got := SeriesFromName("", "Jonathan.Kellerman.Bones.Alex.Delaware.23.2008.RETAIL.EPUB", "Jonathan Kellerman"); len(got) > 0 {
		t.Errorf("guessed %q #%q with no title to subtract", got[0].Name, got[0].Index)
	}
	// A release name with no series between title and number yields nothing
	// rather than an empty series.
	if got := SeriesFromName("Artemis", "Andy.Weir.Artemis.2017.RETAIL.EPUB.eBook-NODE", "Andy Weir"); len(got) > 0 {
		t.Errorf("guessed %q #%q from a book with no series in its name", got[0].Name, got[0].Index)
	}
}

// An ARC suffix describes the copy, not the work. "A Beautiful Friendship-ARC"
// is an Advance Reader Copy of a novel called A Beautiful Friendship, and no
// catalogue lists a book by the longer name -- which is why the series lookup
// could not find it at all. Five books in a 3,840-book library carry one.
func TestStripEditionMarker(t *testing.T) {
	for in, want := range map[string]string{
		"A Beautiful Friendship-ARC":        "A Beautiful Friendship",
		"Mission of Honor-ARC":              "Mission of Honor",
		"War Maid's Choice-ARC":             "War Maid's Choice",
		"The Hot Gate: Troy Rising III-ARC": "The Hot Gate: Troy Rising III",
		"A Beautiful Friendship (ARC)":      "A Beautiful Friendship",
		"Some Book - Uncorrected Proof":     "Some Book",
		// eARC -- the electronic Advance Reader Copy -- in the four shapes
		// that actually occur in the library.
		"Beginnings-eARC":                    "Beginnings",
		"Queen of Wands-eARC":                "Queen of Wands",
		"Uncompromising Honor - eARC":        "Uncompromising Honor",
		"Islands of Rage and Hope (eARC)":    "Islands of Rage and Hope",
		"1636: The Ottoman Onslaught - eARC": "1636: The Ottoman Onslaught",
		"Shadow of Freedom-e-ARC":            "Shadow of Freedom",
		// Not markers: a word that merely contains or ends with those letters.
		"Arcadia":                 "Arcadia",
		"The Lost Arcanum":        "The Lost Arcanum",
		"Raiders of the Lost Arc": "Raiders of the Lost Arc",
		"Noah's Ark":              "Noah's Ark",
		"A Beautiful Friendship":  "A Beautiful Friendship",
		// These contain the letters e-a-r-c. The optional "e" must not reach
		// into a word.
		"Acorna\u2019s Search":                  "Acorna\u2019s Search",
		"Gingerman - In Search of the Tomorrow": "Gingerman - In Search of the Tomorrow",
		"The Search":                            "The Search",
		"Research":                              "Research",
		"Monarch":                               "Monarch",
	} {
		if got := StripEditionMarker(in); got != want {
			t.Errorf("StripEditionMarker(%q) = %q; want %q", in, got, want)
		}
	}

	// A title that is nothing but the marker keeps what it was given: better a
	// strange title than none.
	if got := StripEditionMarker("ARC"); got == "" {
		t.Error("stripping left a book with no title at all")
	}
}

// And the stripped form is what the catalogue records.
func TestTitleNormalisationDropsTheARCSuffix(t *testing.T) {
	res := Title("A Beautiful Friendship-ARC", "", "")
	if res.Title != "A Beautiful Friendship" {
		t.Errorf("Title = %q; want the work's name", res.Title)
	}
}

// A volume number stuck on the end of a series name belongs in the index.
//
// Four Russell Blake books arrived with calibre:series "BLACK 01", "BLACK 03",
// "BLACK 04" and "BLACK 05" and an index of 1.0 on every one, so one
// four-volume series showed up as four one-book series each numbered 1. The
// filenames said [Black 05] and [Black 03]: the right answer was sitting next
// to the wrong one.
//
// The zero padding is the whole signal. Real series names do end in numbers,
// and those must survive untouched.
func TestPaddedVolumeMovesOutOfTheSeriesName(t *testing.T) {
	for _, c := range []struct {
		series, index string
		wantSeries    string
		wantIndex     string
	}{
		{"BLACK 05", "1.0", "BLACK", "5"},
		{"BLACK 01", "1.0", "BLACK", "1"},
		{"The Demon Cycle 01", "", "The Demon Cycle", "1"},
		{"Black Widowers Mysteries 02", "1", "Black Widowers Mysteries", "2"},
		{"Xanth-03", "1.0", "Xanth", "3"},
		{"Wheel of Time #07", "", "Wheel of Time", "7"},
		// A deliberate index is not overwritten; the name is still cleaned.
		{"BLACK 05", "2.5", "BLACK", "2.5"},
		// Real names ending in a number keep it: no padding, nothing to move.
		{"Babylon 5", "3", "Babylon 5", "3"},
		{"Area 51", "2", "Area 51", "2"},
		{"Apollo 13", "1", "Apollo 13", "1"},
		{"Fahrenheit 451", "1", "Fahrenheit 451", "1"},
		{"Blake's 7", "1", "Blake's 7", "1"},
		// Nothing to do.
		{"Dragonriders of Pern", "4", "Dragonriders of Pern", "4"},
		{"", "", "", ""},
	} {
		res := Title("Some Book", c.series, c.index)
		if res.Series != c.wantSeries || res.SeriesIndex != c.wantIndex {
			t.Errorf("Title(_, %q, %q) -> series %q #%q; want %q #%q",
				c.series, c.index, res.Series, res.SeriesIndex, c.wantSeries, c.wantIndex)
		}
	}
}
