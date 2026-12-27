// SPDX-License-Identifier: MIT

package normalize

import "testing"

func TestAuthorInversion(t *testing.T) {
	cases := []struct{ in, want string }{
		{"Christie, Agatha", "Agatha Christie"},
		{"Bujold, Lois McMaster", "Lois McMaster Bujold"},
		{"Corey, James S. A.", "James S. A. Corey"},
		// A bare initial now gains its period, unifying this with the
		// "Arthur C. Clarke" spelling the rest of the library uses.
		{"Clarke, Arthur C", "Arthur C. Clarke"},
		{"Clark, Mary Higgins", "Mary Higgins Clark"},
		{"Agatha Christie", "Agatha Christie"}, // already canonical, idempotent
		{"  Spaced ,  Out  ", "Out Spaced"},
	}
	for _, c := range cases {
		if got := Author(c.in).Value; got != c.want {
			t.Errorf("Author(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestAuthorRefusesUnsafeInversion(t *testing.T) {
	// These all contain a comma but must NOT be inverted.
	cases := []string{
		"Bujold, Lois McMaster - Vorkosigan 04", // series junk in creator field
		"Child, Lee (by Jude Hardin)",           // annotation
		"Agatha Christie, writing as Mary Westmacott",
		"King, Jr.",                         // name suffix
		"Gaiman, Neil and Pratchett, Terry", // multi-author
		"Smith, John & Doe, Jane",
	}
	for _, in := range cases {
		if got := Author(in).Value; got != in {
			t.Errorf("Author(%q) = %q, want unchanged", in, got)
		}
	}
}

func TestAuthorCapsRepair(t *testing.T) {
	cases := []struct{ in, want string }{
		{"ARTHUR C. CLARKE", "Arthur C. Clarke"},
		{"GERARD, CINDY", "Cindy Gerard"}, // inversion + caps repair compose
		{"LYN McCONCHIE", "Lyn McConchie"},
		{"Cindy Gerard", "Cindy Gerard"}, // untouched
	}
	for _, c := range cases {
		if got := Author(c.in).Value; got != c.want {
			t.Errorf("Author(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestAuthorFlags(t *testing.T) {
	cases := []struct{ in, wantFlag string }{
		{"", ReviewAuthorMissing},
		{"3", ReviewAuthorSuspect},
		{"BROWN SANDRA", ReviewAuthorAmbiguous}, // reversed, no comma to prove it
		{"Bujold, Lois McMaster - Vorkosigan 04", ReviewAuthorAmbiguous},
		{"Agatha Christie", ""},
		{"Christie, Agatha", ""},
	}
	for _, c := range cases {
		if got := Author(c.in).Flag; got != c.wantFlag {
			t.Errorf("Author(%q) flag = %q, want %q", c.in, got, c.wantFlag)
		}
	}
}

func TestAuthorIdempotent(t *testing.T) {
	for _, in := range []string{"Christie, Agatha", "ARTHUR C. CLARKE", "GERARD, CINDY", "Lois McMaster Bujold"} {
		once := Author(in).Value
		twice := Author(once).Value
		if once != twice {
			t.Errorf("Author not idempotent for %q: %q then %q", in, once, twice)
		}
	}
}

func TestTitleSeriesExtraction(t *testing.T) {
	cases := []struct{ in, wantTitle, wantSeries, wantIdx string }{
		{"Imperial Lady (Central Asia Series Book 1)", "Imperial Lady", "Central Asia Series", "1"},
		{"Dead Man's Isle (Harlequin Crew #2)", "Dead Man's Isle", "Harlequin Crew", "2"},
		{"The Stars Below (Vega Jane, Book 4)", "The Stars Below", "Vega Jane", "4"},
		{"The Hit (Will Robie Book 2)", "The Hit", "Will Robie", "2"},
		{"Plain Title", "Plain Title", "", ""},
	}
	for _, c := range cases {
		got := Title(c.in, "", "")
		if got.Title != c.wantTitle || got.Series != c.wantSeries || got.SeriesIndex != c.wantIdx {
			t.Errorf("Title(%q) = (%q, %q, %q), want (%q, %q, %q)",
				c.in, got.Title, got.Series, got.SeriesIndex, c.wantTitle, c.wantSeries, c.wantIdx)
		}
	}
}

func TestTitleSeriesPrefixExtraction(t *testing.T) {
	cases := []struct{ in, wantTitle, wantSeries, wantIdx string }{
		{"Xanth 03 - Castle Roogna", "Castle Roogna", "Xanth", "3"},
		{"Xanth 33 - Jumper Cable", "Jumper Cable", "Xanth", "33"},
		{"Bio of a Space Tyrant 1 - Refugee", "Refugee", "Bio of a Space Tyrant", "1"},
		{"Chronicles of Amber #01 - Nine Princes in Amber", "Nine Princes in Amber", "Chronicles of Amber", "1"},
		{"Darktower 6 – Song of Susannah", "Song of Susannah", "Darktower", "6"},
		{"Colter Shaw 3.5 - The Deadline Clock", "The Deadline Clock", "Colter Shaw", "3.5"},
		{"[Acorna 08] - First Warning", "First Warning", "Acorna", "8"},
		{"Evan Smoak 07 - Dark Horse - Der Außenseiter", "Dark Horse - Der Außenseiter", "Evan Smoak", "7"},
		{"Agatha Christie - Hercule Poirot 07 - Peril at End House", "Peril at End House", "Hercule Poirot", "7"},
		{"Book 15 - Clarissa Oakes", "Clarissa Oakes", "", "15"},
		{"Volume 2 - The Restaurant At The End Of The Universe", "The Restaurant At The End Of The Universe", "", "2"},
		// Left alone: colon separators, years, nested series, no number.
		{"Liberty 1784: The Second War for Independence", "Liberty 1784: The Second War for Independence", "", ""},
		{"The Primal Hunter 11: A LitRPG Adventure", "The Primal Hunter 11: A LitRPG Adventure", "", ""},
		{"Dune 2000 - A Retrospective", "Dune 2000 - A Retrospective", "", ""},
		{"Valdemar 01 - [Mage Wars 03] - The Silver Gryphon", "Valdemar 01 - [Mage Wars 03] - The Silver Gryphon", "", ""},
		{"The Complete Vampire Project Series: (Books 1 - 5)", "The Complete Vampire Project Series: (Books 1 - 5)", "", ""},
		{"Spider-Man - Forever Young", "Spider-Man - Forever Young", "", ""},
	}
	for _, c := range cases {
		got := Title(c.in, "", "")
		if got.Title != c.wantTitle || got.Series != c.wantSeries || got.SeriesIndex != c.wantIdx {
			t.Errorf("Title(%q) = (%q, %q, %q), want (%q, %q, %q)",
				c.in, got.Title, got.Series, got.SeriesIndex, c.wantTitle, c.wantSeries, c.wantIdx)
		}
	}
}

func TestTitleSeriesPrefixKeepsExistingSeries(t *testing.T) {
	got := Title("Bond 10 - The Spy Who Loved Me", "James Bond (Original Series)", "10.0")
	if got.Title != "The Spy Who Loved Me" || got.Series != "James Bond (Original Series)" || got.SeriesIndex != "10.0" {
		t.Errorf("got (%q, %q, %q)", got.Title, got.Series, got.SeriesIndex)
	}
}

func TestTitleNeverOverwritesExistingSeries(t *testing.T) {
	got := Title("Imperial Lady (Central Asia Series Book 1)", "Real Series", "9")
	if got.Series != "Real Series" || got.SeriesIndex != "9" {
		t.Errorf("existing series clobbered: got (%q, %q)", got.Series, got.SeriesIndex)
	}
	if got.Title != "Imperial Lady" {
		t.Errorf("title should still be cleaned, got %q", got.Title)
	}
}

func TestTitleIdempotent(t *testing.T) {
	for _, in := range []string{"Imperial Lady (Central Asia Series Book 1)", "The Hit (Will Robie Book 2)", "Xanth 03 - Castle Roogna"} {
		first := Title(in, "", "")
		second := Title(first.Title, first.Series, first.SeriesIndex)
		if second.Title != first.Title || second.Series != first.Series {
			t.Errorf("Title not idempotent for %q", in)
		}
	}
}

func TestTitlePreservesSubtitleParens(t *testing.T) {
	// Trailing parens that are not series annotations must survive.
	in := "Finders Killers: (A Wallace Mack Thriller)"
	if got := Title(in, "", "").Title; got != in {
		t.Errorf("Title(%q) = %q, want unchanged", in, got)
	}
}

func TestSeriesNameRejectsGenres(t *testing.T) {
	// A genre label in calibre:series would group unrelated books together.
	for _, in := range []string{"Horror", "Fantasy", "Science Fiction", "Mystery"} {
		if got := Title("Some Book", in, "1").Series; got != "" {
			t.Errorf("Title series for %q = %q, want empty", in, got)
		}
	}
	// Real series names survive, including ones containing a genre word.
	for _, in := range []string{"Discworld", "Jack Reacher", "Hercule Poirot Mystery"} {
		if got := Title("Some Book", in, "1").Series; got != in {
			t.Errorf("Title series for %q = %q, want unchanged", in, got)
		}
	}
}

func TestAuthorNonLatinScripts(t *testing.T) {
	cases := []struct {
		in       string
		want     string
		wantFlag string
	}{
		// Cyrillic
		{"Фёдор Достоевский", "Фёдор Достоевский", ""},
		{"Достоевский, Фёдор", "Фёдор Достоевский", ""},
		{"А.С. Пушкин", "А. С. Пушкин", ""},
		{"А С Пушкин", "А. С. Пушкин", ""},
		{"Пушкин, А.С.", "А. С. Пушкин", ""},
		{"ДОСТОЕВСКИЙ, ФЁДОР", "Фёдор Достоевский", ""},
		{"фёдор достоевский", "Фёдор Достоевский", ""},
		{"ДОСТОЕВСКИЙ ФЁДОР", "Достоевский Фёдор", ReviewAuthorAmbiguous},
		// Greek
		{"Νίκος Καζαντζάκης", "Νίκος Καζαντζάκης", ""},
		{"Καζαντζάκης, Νίκος", "Νίκος Καζαντζάκης", ""},
		// Caseless scripts (Japanese, Chinese, Korean, Arabic, Hebrew, Devanagari)
		{"村上春樹", "村上春樹", ""},
		{"村上 春樹", "村上 春樹", ""},
		{"刘慈欣", "刘慈欣", ""},
		{"李 白", "李 白", ""},
		{"한강", "한강", ""},
		{"한 강", "한 강", ""},
		{"نجيب محفوظ", "نجيب محفوظ", ""},
		{"עמוס עוז", "עמוס עוז", ""},
		{"मुंशी प्रेमचंद", "मुंशी प्रेमचंद", ""},
		// Accented Latin
		{"Émile Zola", "Émile Zola", ""},
		{"ZOLA, ÉMILE", "Émile Zola", ""},
		{"ÉMILE ZOLA", "Émile Zola", ReviewAuthorAmbiguous},
		{"łukasz orbitowski", "Łukasz Orbitowski", ""},
		// Genuine junk (digits, punctuation, symbols) must still be flagged suspect
		{"3", "3", ReviewAuthorSuspect},
		{"12345", "12345", ReviewAuthorSuspect},
		{"---", "---", ReviewAuthorSuspect},
		{"...", "...", ReviewAuthorSuspect},
		{"?!@#", "?!@#", ReviewAuthorSuspect},
		{"📚", "📚", ReviewAuthorSuspect},
	}
	for _, c := range cases {
		got := Author(c.in)
		if got.Value != c.want || got.Flag != c.wantFlag {
			t.Errorf("Author(%q) = (%q, flag=%q), want (%q, flag=%q)",
				c.in, got.Value, got.Flag, c.want, c.wantFlag)
		}
		if c.wantFlag == "" {
			again := Author(got.Value)
			if again.Value != got.Value || again.Flag != "" {
				t.Errorf("Author(%q) not idempotent: second pass = (%q, flag=%q)",
					c.in, again.Value, again.Flag)
			}
		}
	}
}

func TestTitleAndStripAuthorNonLatin(t *testing.T) {
	titleCases := []struct {
		in   string
		want string
	}{
		{"Преступление и наказание", "Преступление и наказание"},
		{"ВОЙНА И МИР", "Война И Мир"},
		{"ノルウェイの森", "ノルウェイの森"},
		{"三体", "三体"},
		{"채식주의자", "채식주의자"},
		{"أولاد حارتنا", "أولاد حارتنا"},
	}
	for _, c := range titleCases {
		got := Title(c.in, "", "")
		if got.Title != c.want || got.Flag != "" {
			t.Errorf("Title(%q) = (%q, flag=%q), want (%q, flag=\"\")",
				c.in, got.Title, got.Flag, c.want)
		}
	}

	stripCases := []struct {
		title, author, want string
	}{
		{"Фёдор Достоевский - Преступление и наказание", "Фёдор Достоевский", "Преступление и наказание"},
		{"Преступление и наказание - Издание второе", "Фёдор Достоевский", "Преступление и наказание - Издание второе"},
		{"José Saramago - Ensaio sobre a Cegueira", "José Saramago", "Ensaio sobre a Cegueira"},
	}
	for _, c := range stripCases {
		if got := StripAuthorFromTitle(c.title, c.author); got != c.want {
			t.Errorf("StripAuthorFromTitle(%q, %q) = %q, want %q", c.title, c.author, got, c.want)
		}
	}
}
