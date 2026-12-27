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

func TestScoreNonLatinMetadataNoFalsePositives(t *testing.T) {
	desc := "A complete book description with enough text to pass the minimum length threshold for metadata scoring, repeated here to exceed two hundred bytes cleanly so no_description is not raised during review."
	cases := []struct {
		name   string
		title  string
		author string
	}{
		{"Cyrillic", "Преступление и наказание", "Фёдор Достоевский"},
		{"Cyrillic inverted", "Война и мир", "Толстой, Лев"},
		{"Japanese", "ノルウェイの森", "村上春樹"},
		{"Chinese", "三体", "刘慈欣"},
		{"Korean", "채식주의자", "한강"},
		{"Arabic", "أولاد حارتنا", "نجيب محفوظ"},
		{"Greek", "Βίος και Πολιτεία του Αλέξη Ζορμπά", "Νίκος Καζαντζάκης"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			authorRes := Author(c.author)
			titleRes := Title(c.title, "", "")
			q := Score(QualityInput{
				Title:       titleRes.Title,
				Author:      authorRes.Value,
				Description: desc,
				Category:    "Classics",
				Identifier:  "9780000000001",
				CoverName:   "cover.jpg",
				CoverWidth:  600,
				CoverHeight: 900,
				AuthorFlag:  authorRes.Flag,
				TitleFlag:   titleRes.Flag,
			})
			if q.Score != 100 || len(q.Flags) != 0 {
				t.Errorf("Score(%s) = (score=%d, flags=%v), want (100, [])", c.name, q.Score, q.Flags)
			}
		})
	}
}
