// SPDX-License-Identifier: MIT

package normalize

import "testing"

// The variant spellings actually found in the library, each with the one form
// they must all collapse to. Every pair here was a separate author shelf.
func TestAuthorCanonicalizesRealLibraryVariants(t *testing.T) {
	cases := []struct{ in, want string }{
		// Initial spacing -- the largest cause, 199 books on Chaney alone.
		{"J.N. Chaney", "J. N. Chaney"},
		{"J. N. Chaney", "J. N. Chaney"},
		{"Chaney, J.N.", "J. N. Chaney"},
		{"J.R.R. Tolkien", "J. R. R. Tolkien"},
		{"J. R. R. Tolkien", "J. R. R. Tolkien"},
		{"Tolkien, J.R.R.", "J. R. R. Tolkien"},
		{"James S.A. Corey", "James S. A. Corey"},
		{"James S. A. Corey", "James S. A. Corey"},
		{"P.J. Tracy", "P. J. Tracy"},
		{"PJ Tracy", "P. J. Tracy"},
		{"FX Holden", "F. X. Holden"},
		// A bare initial gains its period.
		{"Philip K Dick", "Philip K. Dick"},
		{"Philip K. Dick", "Philip K. Dick"},
		{"Kevin J Anderson", "Kevin J. Anderson"},
		// Punctuation left stuck to the name.
		{"Piers Anthony.", "Piers Anthony"},
		{"Naomi Novik;", "Naomi Novik"},
		{"Norton, Andre;", "Andre Norton"},
		{"Koontz , Dean", "Dean Koontz"},
		// Case.
		{"steve higgs", "Steve Higgs"},
		{"ALASTAIR REYNOLDS", "Alastair Reynolds"},
		{"Anne Mccaffrey", "Anne McCaffrey"},
		{"SHAKESPEARE, WILLIAM", "William Shakespeare"},
		// Whitespace.
		{"Elizabeth   Lowell", "Elizabeth Lowell"},
		// Plain comma inversion still works.
		{"King, Stephen", "Stephen King"},
		{"Kellerman, Jonathan", "Jonathan Kellerman"},
	}
	for _, c := range cases {
		if got := Author(c.in).Value; got != c.want {
			t.Errorf("Author(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// Canonicalization must be idempotent: scans run it on every pass.
func TestAuthorCanonicalIsIdempotent(t *testing.T) {
	for _, in := range []string{
		"J. R. R. Tolkien", "Philip K. Dick", "Anne McCaffrey", "King, Jr.",
		"Stephen King", "J. N. Chaney", "F. X. Holden",
	} {
		once := Author(in).Value
		twice := Author(once).Value
		if once != twice {
			t.Errorf("Author(%q) = %q, then %q -- not idempotent", in, once, twice)
		}
	}
}

// Things that look like initial runs but are not.
func TestAuthorLeavesNonInitialsAlone(t *testing.T) {
	cases := []struct{ in, want string }{
		{"King, Jr.", "King, Jr."},   // suffix, not an inversion
		{"Henry VIII", "Henry VIII"}, // roman numeral
		{"Ursula K. Le Guin", "Ursula K. Le Guin"},
		{"Hans Christian Andersen", "Hans Christian Andersen"},
	}
	for _, c := range cases {
		if got := Author(c.in).Value; got != c.want {
			t.Errorf("Author(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// The author's name leaking into its own title is a filename convention that
// reached dc:title. It shows in the UI as plain redundancy.
func TestStripAuthorFromTitle(t *testing.T) {
	cases := []struct{ title, author, want string }{
		// The real instances found in the library.
		{"First by Ali Hazelwood", "Ali Hazelwood", "First"},
		{"The Hanging Stranger Eleven Stories by Philip K. Dick", "Philip K. Dick",
			"The Hanging Stranger Eleven Stories"},
		{"Dead Hand by Isaac Asimov", "Isaac Asimov", "Dead Hand"},
		{"Andre Norton - Shadow Hawk", "Andre Norton", "Shadow Hawk"},
		// Punctuation and spelling differences must not prevent the match.
		{"Youth, by Isaac Asimov", "Isaac Asimov", "Youth"},
		{"Nightfall by Isaac  Asimov", "isaac asimov", "Nightfall"},

		// "by" that is part of the title, not an attribution.
		{"Tiger by the Tail", "John Ringo", "Tiger by the Tail"},
		{"Death by Black Hole", "Neil deGrasse Tyson", "Death by Black Hole"},
		{"Gone by Midnight", "Jane Harper", "Gone by Midnight"},
		// A different person's name must not be stripped.
		{"Douglas Adams's Starship Titanic", "Terry Jones", "Douglas Adams's Starship Titanic"},
		{"The Hanging Stranger by Philip K. Dick", "Isaac Asimov",
			"The Hanging Stranger by Philip K. Dick"},
		// A dash that separates title parts rather than author from title.
		{"Shadow Hawk - Special Edition", "Andre Norton", "Shadow Hawk - Special Edition"},
		// Never strip the whole title away.
		{"Ali Hazelwood", "Ali Hazelwood", "Ali Hazelwood"},
		{"by Isaac Asimov", "Isaac Asimov", "by Isaac Asimov"},
		// A single shared word is not enough.
		{"Youth by Youth", "Youth Collective", "Youth by Youth"},
		// No author known: nothing to strip against.
		{"First by Ali Hazelwood", "", "First by Ali Hazelwood"},
	}
	for _, c := range cases {
		if got := StripAuthorFromTitle(c.title, c.author); got != c.want {
			t.Errorf("StripAuthorFromTitle(%q, %q) = %q, want %q", c.title, c.author, got, c.want)
		}
	}
}

func TestStripAuthorFromTitleIsIdempotent(t *testing.T) {
	for _, c := range [][2]string{
		{"First by Ali Hazelwood", "Ali Hazelwood"},
		{"Andre Norton - Shadow Hawk", "Andre Norton"},
		{"Tiger by the Tail", "John Ringo"},
	} {
		once := StripAuthorFromTitle(c[0], c[1])
		twice := StripAuthorFromTitle(once, c[1])
		if once != twice {
			t.Errorf("%q -> %q -> %q: not idempotent", c[0], once, twice)
		}
	}
}
