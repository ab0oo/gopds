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
