package normalize

import "testing"

// Four books in a real library declare both ar-SA and en-US. Reading the
// spec-primary first element reports an English novel as Arabic, and that
// drove a non-English purge. Metadata alone cannot say which is right, so the
// contradiction is flagged rather than silently resolved.
func TestScoreFlagsContradictoryLanguages(t *testing.T) {
	base := QualityInput{Title: "Snow", Author: "Ronald Malfi", Description: "x",
		Category: "Fiction", Identifier: "9780000000001", CoverName: "cover.jpg",
		CoverWidth: 600, CoverHeight: 900}

	for _, c := range []struct {
		name  string
		langs []string
		want  bool
	}{
		{"single language", []string{"en-US"}, false},
		{"none declared", nil, false},
		{"same value twice", []string{"en-US", "en-US"}, false},
		{"contradictory", []string{"ar-SA", "en-US"}, true},
		{"three, two distinct", []string{"ar-SA", "en-GB", "en-US"}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := base
			in.Languages = c.langs
			got := false
			for _, f := range Score(in).Flags {
				if f == ReviewLanguageAmbiguous {
					got = true
				}
			}
			if got != c.want {
				t.Errorf("languages %v: flagged=%v want=%v", c.langs, got, c.want)
			}
		})
	}
}
