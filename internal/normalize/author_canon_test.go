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
