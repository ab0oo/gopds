package scanner

import (
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/ab0oo/gopds/internal/normalize"
)

// Tests that protect the gate itself.
//
// Every unit test in this package can pass while the project is unprotected,
// in two ways that have both already happened here in spirit:
//
//   - The guard is correct but no longer CALLED. Delete the
//     assertNoRewriteRegression line from a write path and every test about
//     the guard still passes.
//   - The guard is called but has been WEAKENED. integrityTags was once three
//     fields; trimming it back would turn the suite green while reopening the
//     hole that cost 70 books.
//
// So these assert the wiring and the breadth, not the behaviour.

// A deliberately lossy rewrite pushed through the REAL write path must be
// refused. This fails if anyone removes the guard from rewriteEPUBOPF.
func TestWritePathIsWiredToTheGuard(t *testing.T) {
	const opf = `<package version="2.0" unique-identifier="uuid_id"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:opf="http://www.idpf.org/2007/opf">
<dc:title>Kept</dc:title>
<dc:creator opf:role="aut">An Author</dc:creator>
<dc:identifier id="uuid_id" opf:scheme="uuid">abc</dc:identifier>
<dc:description>One.</dc:description>
<dc:description>Two.</dc:description>
<dc:language>en</dc:language>
</metadata><manifest><item id="ch" href="Text/chapter1.xhtml" media-type="application/xhtml+xml"/></manifest></package>`

	dir := t.TempDir()
	path := buildEPUBWithOPF(t, dir, "book.epub", opf)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// the shape of every bug this project shipped: drop repeated elements
	lossy := func(doc []byte) ([]byte, error) {
		re := regexp.MustCompile(`(?is)<dc:description\b[^>]*>.*?</dc:description>`)
		first := re.Find(doc)
		out := re.ReplaceAll(doc, nil)
		return regexp.MustCompile(`(?i)</metadata>`).ReplaceAll(out, append(first, []byte("</metadata>")...)), nil
	}
	if _, err := rewriteEPUBOPF(path, lossy); err == nil {
		t.Error("a lossy rewrite went through the real write path unchallenged -- is the guard still called?")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Error("the refused write still modified the file")
	}
}

// The guard must cover the whole Dublin Core element set, not a shortlist of
// the fields that have already bitten us.
func TestGuardCoversTheWholeDublinCoreSet(t *testing.T) {
	// The 15 Dublin Core 1.1 elements. This list does not change; if the
	// vocabulary gains one, that is a deliberate edit here.
	want := []string{
		"contributor", "coverage", "creator", "date", "description", "format",
		"identifier", "language", "publisher", "relation", "rights", "source",
		"subject", "title", "type",
	}
	have := map[string]bool{}
	for _, t := range integrityTags {
		have[t] = true
	}
	var missing []string
	for _, w := range want {
		if !have[w] {
			missing = append(missing, w)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		t.Errorf("integrityTags no longer covers Dublin Core; missing: %s\n"+
			"A guard scoped to the fields a bug was already found in cannot catch the next one.",
			strings.Join(missing, ", "))
	}
}

// The corpus must keep covering the shapes that actually exist in real
// libraries. Deleting a shape is how a gate quietly stops gating.
func TestCorpusStillCoversTheAwkwardShapes(t *testing.T) {
	const minShapes = 8
	books := corpus()
	if len(books) < minShapes {
		t.Fatalf("corpus has %d shapes, expected at least %d", len(books), minShapes)
	}

	// Each characteristic below was observed in a real 3,836-book library and
	// is the reason a shape is in the corpus. The counts are in the comments
	// of corpus_test.go.
	type check struct {
		name  string
		found func(opf string) bool
	}
	checks := []check{
		{"repeated dc:description", func(s string) bool { return strings.Count(s, "<dc:description") > 1 }},
		{"repeated dc:date", func(s string) bool { return strings.Count(s, "<dc:date") > 1 }},
		{"repeated dc:subject", func(s string) bool { return strings.Count(s, "<dc:subject") > 1 }},
		{"repeated dc:creator", func(s string) bool { return strings.Count(s, "<dc:creator") > 1 }},
		{"repeated dc:title (EPUB3 subtitle)", func(s string) bool { return strings.Count(s, "<dc:title") > 1 }},
		{"contradictory dc:language", func(s string) bool {
			return strings.Contains(s, "ar-SA") && strings.Contains(s, "en-US")
		}},
		{"EPUB3 meta refines", func(s string) bool { return strings.Contains(s, "refines=") }},
		// Added after a sweep over a real library found that `[^>]*>` treats a
		// self-closing element as an opening tag. None of the shapes mined for
		// the corpus originally had one, and 8.8% of real books do.
		{"self-closing Dublin Core element", func(s string) bool {
			return regexp.MustCompile(`<dc:[a-z]+\s*/>`).MatchString(s)
		}},
		{"dangling unique-identifier", func(s string) bool {
			m := regexp.MustCompile(`unique-identifier="([^"]+)"`).FindStringSubmatch(s)
			return m != nil && !regexp.MustCompile(`<(?:dc:)?identifier[^>]*\bid="`+regexp.QuoteMeta(m[1])+`"`).MatchString(s)
		}},
		{"Dublin Core without a dc: prefix", func(s string) bool {
			return strings.Contains(s, "<title>") && !strings.Contains(s, "<dc:title")
		}},
		{"cover via <meta name=cover>", func(s string) bool { return strings.Contains(s, `name="cover"`) }},
		{"cover via properties=cover-image", func(s string) bool { return strings.Contains(s, "cover-image") }},
		{"no declared cover", func(s string) bool {
			return !strings.Contains(s, `name="cover"`) && !strings.Contains(s, "cover-image")
		}},
		{"identifier scheme MOBI-ASIN", func(s string) bool { return strings.Contains(s, "MOBI-ASIN") }},
		{"package version absent", func(s string) bool { return !strings.Contains(s, "version=") }},
		{"OPF away from content.opf", func(s string) bool { return false }}, // checked via opfPath below
	}
	var opfs []string
	offRoot := false
	for _, b := range books {
		for _, e := range b.entries {
			if e[0] == b.opfPath {
				opfs = append(opfs, e[1])
			}
		}
		if b.opfPath != "content.opf" {
			offRoot = true
		}
	}
	for _, c := range checks {
		if c.name == "OPF away from content.opf" {
			if !offRoot {
				t.Errorf("corpus no longer covers: %s", c.name)
			}
			continue
		}
		covered := false
		for _, o := range opfs {
			if c.found(o) {
				covered = true
				break
			}
		}
		if !covered {
			t.Errorf("corpus no longer covers: %s", c.name)
		}
	}
}

// The guarantee for our own code.
//
// Every internal caller reads the file, changes what it means to change, and
// writes it back -- none of them intends to empty a field. So an update that
// declares no clears must be incapable of deleting an element, whatever the
// writer does. If a future caller needs to clear something it has to say so,
// and saying so is the only way the guard stands down.
func TestAnUpdateThatDeclaresNoClearsCannotDeleteAnything(t *testing.T) {
	const opf = `<package version="2.0" unique-identifier="uuid_id"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:opf="http://www.idpf.org/2007/opf">
<dc:title>Kept</dc:title>
<dc:creator opf:role="aut">An Author</dc:creator>
<dc:identifier id="uuid_id">abc</dc:identifier>
<dc:language>en-GB</dc:language>
<dc:publisher>A Publisher</dc:publisher>
<dc:date opf:event="publication">1968-07-01</dc:date>
<dc:description>A blurb.</dc:description>
<dc:subject>SF</dc:subject>
</metadata><manifest><item id="ch" href="Text/chapter1.xhtml" media-type="application/xhtml+xml"/></manifest></package>`

	// An update holding only a title -- the shape a careless internal caller
	// would produce. With nothing declared cleared, every other field must
	// survive or the write must be refused.
	dir := t.TempDir()
	path := buildEPUBWithOPF(t, dir, "book.epub", opf)
	before := summariseOPF([]byte(opf))

	_, err := UpdateEPUBMetadata(path, MetadataUpdate{Title: "Kept"})

	doc, rerr := readOPFFromEPUB(path)
	if rerr != nil {
		t.Fatalf("file unreadable after the write: %v", rerr)
	}
	if reg := summariseOPF(doc).regressionAgainst(before, nil); reg != nil {
		t.Fatalf("an update declaring no clears destroyed metadata (err=%v): %v", err, reg)
	}
	if err != nil {
		t.Logf("write refused, file intact: %v", err)
	}
}

// And the exemption, when declared, is limited to what was named.
func TestADeclaredClearExemptsOnlyThatField(t *testing.T) {
	u := MetadataUpdate{DeclaredTags: map[string]int{"publisher": 0}}
	if !u.removes("publisher") {
		t.Error("the declared field is not exempt")
	}
	for _, tag := range []string{"title", "language", "date", "description", "subject"} {
		if u.removes(tag) {
			t.Errorf("%q is exempt but was never declared", tag)
		}
	}
	// nothing declared means nothing exempt
	if len(MetadataUpdate{Title: "x"}.declaredTags()) != 0 {
		t.Error("an update with no declaration exempts something")
	}
	if (MetadataUpdate{Title: "x"}).removes("title") {
		t.Error("an undeclared field may be removed")
	}
}

// A declaration authorises a loss only down to the number of values the caller
// supplied. Replacing three subjects with one leaves one; a write that leaves
// none is still a bug, and still refused.
func TestADeclaredListMayShrinkOnlyToWhatWasAskedFor(t *testing.T) {
	before := summariseOPF([]byte(`<package><metadata>` +
		`<dc:title>T</dc:title><dc:subject>A</dc:subject>` +
		`<dc:subject>B</dc:subject><dc:subject>C</dc:subject></metadata></package>`))
	oneLeft := summariseOPF([]byte(`<package><metadata>` +
		`<dc:title>T</dc:title><dc:subject>A</dc:subject></metadata></package>`))
	noneLeft := summariseOPF([]byte(`<package><metadata>` +
		`<dc:title>T</dc:title></metadata></package>`))

	declared := map[string]int{"subject": 1}
	if err := oneLeft.regressionAgainst(before, declared); err != nil {
		t.Errorf("pruning three subjects to the one that was asked for was refused: %v", err)
	}
	if err := noneLeft.regressionAgainst(before, declared); err == nil {
		t.Error("a write that left none of the requested subject was accepted")
	}
	// Without the declaration, the same prune is damage.
	if err := oneLeft.regressionAgainst(before, nil); err == nil {
		t.Error("an undeclared prune from three subjects to one was accepted")
	}
}

// Declaring one field must not stand the guard down on the others -- the
// v0.0.9 failure, in a new costume.
func TestDeclaringOneFieldProtectsTheRest(t *testing.T) {
	before := summariseOPF([]byte(`<package><metadata>` +
		`<dc:title>T</dc:title><dc:publisher>P</dc:publisher>` +
		`<dc:date>2001</dc:date><dc:date>2002</dc:date>` +
		`<dc:description>D</dc:description></metadata></package>`))
	after := summariseOPF([]byte(`<package><metadata>` +
		`<dc:title>T</dc:title>` +
		`<dc:date>2001</dc:date><dc:date>2002</dc:date>` +
		`<dc:description>D</dc:description></metadata></package>`))
	if err := after.regressionAgainst(before, map[string]int{"publisher": 0}); err != nil {
		t.Fatalf("the declared clear was refused: %v", err)
	}
	// Same declaration, but the write also drops a date it never mentioned.
	alsoLostADate := summariseOPF([]byte(`<package><metadata>` +
		`<dc:title>T</dc:title><dc:date>2001</dc:date>` +
		`<dc:description>D</dc:description></metadata></package>`))
	err := alsoLostADate.regressionAgainst(before, map[string]int{"publisher": 0})
	if err == nil {
		t.Fatal("clearing the publisher let an unmentioned dc:date be deleted too")
	}
	if !strings.Contains(err.Error(), "dc:date") {
		t.Errorf("refusal blames the wrong field: %v", err)
	}
}

// The property the writer now carries on its own, without leaning on the
// guard: a caller that leaves a field empty does not delete it. This is the
// difference between "the damaging write is refused" and "the write does the
// right thing" -- an internal caller holding a partial record used to get a
// hard refusal here, which is safe but broken. It should simply succeed and
// leave what it never mentioned alone.
func TestAWriterGivenEmptyFieldsLeavesThemAlone(t *testing.T) {
	dir := t.TempDir()
	const opf = `<package version="3.0" unique-identifier="bookid"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:opf="http://www.idpf.org/2007/opf">
<dc:title>Dragonflight</dc:title>
<dc:creator opf:role="aut">Anne McCaffrey</dc:creator>
<dc:identifier id="bookid">urn:isbn:9780345335463</dc:identifier>
<dc:language>en</dc:language>
<dc:publisher>Del Rey</dc:publisher>
<dc:date>1968-07-01</dc:date>
<dc:description>A dragonrider of Pern.</dc:description>
<dc:subject>Fantasy</dc:subject>
<dc:subject>Dragons</dc:subject>
</metadata></package>`
	path := buildEPUBWithOPF(t, dir, "book.epub", opf)

	// Everything but the title is zero, and nothing is declared: exactly what
	// an internal caller that only knows the title looks like.
	if _, err := UpdateEPUBMetadata(path, MetadataUpdate{Title: "Dragonflight (Revised)"}); err != nil {
		t.Fatalf("a write that mentions only the title was refused: %v", err)
	}

	live, err := ExtractLiveMetadata(path)
	if err != nil {
		t.Fatalf("file unreadable after the write: %v", err)
	}
	if live.Title != "Dragonflight (Revised)" {
		t.Errorf("title = %q; the one field that was asked for did not change", live.Title)
	}
	for _, f := range []struct{ name, got, want string }{
		{"author", live.Author, "Anne McCaffrey"},
		{"identifier", live.Identifier, "urn:isbn:9780345335463"},
		{"language", live.Language, "en"},
		{"publisher", live.Publisher, "Del Rey"},
		{"date", live.Date, "1968-07-01"},
		{"description", live.Description, "A dragonrider of Pern."},
	} {
		if f.got != f.want {
			t.Errorf("%s = %q; want %q -- an empty field deleted it", f.name, f.got, f.want)
		}
	}
	if len(live.Subjects) != 2 {
		t.Errorf("subjects = %v; want both kept -- a nil list wiped them", live.Subjects)
	}
}

// A declaration lets elements go. It does not let the survivors be downgraded.
//
// This is the hole that opened when declarations were introduced: exempting a
// declared tag from the attribute check as well as the count check. dc:creator
// carries opf:role or file-as in 3,070 books of a 3,824-book library and
// dc:identifier carries opf:scheme in 3,694, so a list write that rebuilt its
// elements bare would have been accepted on nearly every book in the library.
func TestADeclarationDoesNotLicenseStrippingAttributes(t *testing.T) {
	before := summariseOPF([]byte(`<package><metadata>` +
		`<dc:title>T</dc:title>` +
		`<dc:creator opf:role="aut" opf:file-as="Zelazny, Roger">Roger Zelazny</dc:creator>` +
		`<dc:creator opf:role="aut" opf:file-as="Thomas, T. T.">T. T. Thomas</dc:creator>` +
		`</metadata></package>`))

	// Both kept, but rebuilt bare: the write is declared, and still refused.
	stripped := summariseOPF([]byte(`<package><metadata>` +
		`<dc:title>T</dc:title>` +
		`<dc:creator>Roger Zelazny</dc:creator>` +
		`<dc:creator>T. T. Thomas</dc:creator>` +
		`</metadata></package>`))
	err := stripped.regressionAgainst(before, map[string]int{"creator": 2})
	if err == nil {
		t.Fatal("a declared list write stripped opf:role and file-as from both authors and was accepted")
	}
	if !strings.Contains(err.Error(), "dc:creator") {
		t.Errorf("refusal blames the wrong field: %v", err)
	}

	// Pruned to one, which keeps its attributes: allowed.
	prunedWell := summariseOPF([]byte(`<package><metadata>` +
		`<dc:title>T</dc:title>` +
		`<dc:creator opf:role="aut" opf:file-as="Zelazny, Roger">Roger Zelazny</dc:creator>` +
		`</metadata></package>`))
	if err := prunedWell.regressionAgainst(before, map[string]int{"creator": 1}); err != nil {
		t.Errorf("pruning to one author that kept its attributes was refused: %v", err)
	}

	// Pruned to one that lost them: refused.
	prunedBare := summariseOPF([]byte(`<package><metadata>` +
		`<dc:title>T</dc:title><dc:creator>Roger Zelazny</dc:creator>` +
		`</metadata></package>`))
	if err := prunedBare.regressionAgainst(before, map[string]int{"creator": 1}); err == nil {
		t.Error("the surviving author lost opf:role and file-as, and that was accepted")
	}
}

// Nor does a declaration license collapsing two values into one.
func TestADeclarationDoesNotLicenseCollapsingValues(t *testing.T) {
	before := summariseOPF([]byte(`<package><metadata><dc:title>T</dc:title>` +
		`<dc:subject>Fiction</dc:subject><dc:subject>Westerns</dc:subject>` +
		`</metadata></package>`))
	collapsed := summariseOPF([]byte(`<package><metadata><dc:title>T</dc:title>` +
		`<dc:subject>Fiction</dc:subject><dc:subject>Fiction</dc:subject>` +
		`</metadata></package>`))
	if err := collapsed.regressionAgainst(before, map[string]int{"subject": 2}); err == nil {
		t.Error("a declared write overwrote one subject with another's text and was accepted")
	}
}

// The real writer must satisfy the rule above on a real shape, not just the
// guard in isolation: a subject edit has to keep the attributes of the
// subjects it keeps.
func TestASubjectEditKeepsTheAttributesOfSurvivingSubjects(t *testing.T) {
	dir := t.TempDir()
	const opf = `<package version="2.0" unique-identifier="bookid"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:opf="http://www.idpf.org/2007/opf">
<dc:title>Riders of the Purple Sage</dc:title>
<dc:creator opf:role="aut" opf:file-as="Grey, Zane">Zane Grey</dc:creator>
<dc:identifier id="bookid" opf:scheme="ISBN">9780060598363</dc:identifier>
<dc:subject opf:authority="BISAC" id="s1">Fiction</dc:subject>
<dc:subject opf:authority="BISAC" id="s2">Westerns</dc:subject>
</metadata></package>`
	path := buildEPUBWithOPF(t, dir, "book.epub", opf)

	// Keep "Westerns", drop "Fiction", add one.
	if _, err := UpdateEPUBMetadata(path, MetadataUpdate{
		Title:        "Riders of the Purple Sage",
		Subjects:     []string{"Westerns", "Classics"},
		DeclaredTags: map[string]int{"subject": 2},
	}); err != nil {
		t.Fatalf("a declared subject edit was refused: %v", err)
	}

	doc, err := readOPFFromEPUB(path)
	if err != nil {
		t.Fatal(err)
	}
	got := string(doc)
	if !strings.Contains(got, `<dc:subject opf:authority="BISAC" id="s2">Westerns</dc:subject>`) {
		t.Errorf("the surviving subject lost its attributes:\n%s", got)
	}
	if strings.Contains(got, "Fiction") {
		t.Error("the subject the caller dropped is still there")
	}
	if !strings.Contains(got, "Classics") {
		t.Error("the new subject was not added")
	}
	live, err := ExtractLiveMetadata(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(live.Subjects) != 2 {
		t.Errorf("subjects = %v; want exactly the two asked for", live.Subjects)
	}
	// And the fields it never mentioned are untouched, attributes included.
	if !strings.Contains(got, `opf:file-as="Grey, Zane"`) || !strings.Contains(got, `opf:scheme="ISBN"`) {
		t.Errorf("an unmentioned field lost its attributes:\n%s", got)
	}
}

// The guard makes three distinct checks per field -- element count, attributes,
// and distinct values collapsing -- and this pins all three for all 15 tags.
//
// TestGuardCoversTheWholeDublinCoreSet pins the tag LIST, which is not the
// same thing: gating a check on some new condition narrows the guard across
// every field while that test stays green. That happened the day declarations
// were added, when a declared tag stopped being attribute-checked at all.
func TestEveryCheckIsInForceForEveryTag(t *testing.T) {
	opf := func(body string) opfIntegrity {
		return summariseOPF([]byte(`<package><metadata>` + body + `</metadata></package>`))
	}
	for _, tag := range integrityTags {
		t.Run(tag, func(t *testing.T) {
			el := func(attrs, text string) string {
				return `<dc:` + tag + attrs + `>` + text + `</dc:` + tag + `>`
			}
			before := opf(el(` opf:role="aut" id="a1"`, "A") + el("", "B"))
			if before.counts[tag] != 2 || before.attributed[tag] != 1 {
				t.Fatalf("fixture wrong: counts=%d attributed=%d", before.counts[tag], before.attributed[tag])
			}

			cases := []struct {
				what     string
				after    opfIntegrity
				declared map[string]int
			}{
				{"an element was deleted", opf(el(` opf:role="aut" id="a1"`, "A")), nil},
				{"attributes were stripped", opf(el("", "A") + el("", "B")), nil},
				{"two values collapsed into one", opf(el(` opf:role="aut" id="a1"`, "A") + el("", "A")), nil},
				// Declaring the field does not buy the last two.
				{"attributes were stripped from a declared field",
					opf(el("", "A") + el("", "B")), map[string]int{tag: 2}},
				{"a declared field collapsed two values into one",
					opf(el(` opf:role="aut" id="a1"`, "A") + el("", "A")), map[string]int{tag: 2}},
			}
			for _, c := range cases {
				if err := c.after.regressionAgainst(before, c.declared); err == nil {
					t.Errorf("dc:%s: %s, and the guard accepted it", tag, c.what)
				}
			}

			// And the guard must still accept an untouched document and an
			// honest declared prune, or it is useless rather than safe.
			if err := before.regressionAgainst(before, nil); err != nil {
				t.Errorf("dc:%s: an identical document was refused: %v", tag, err)
			}
			pruned := opf(el(` opf:role="aut" id="a1"`, "A"))
			if err := pruned.regressionAgainst(before, map[string]int{tag: 1}); err != nil {
				t.Errorf("dc:%s: a declared prune to one surviving element was refused: %v", tag, err)
			}
		})
	}
}

// A self-closing Dublin Core element must not swallow the elements after it.
//
// `<dc:subject/>` is a legal empty element, and 335 books in a 3,824-book
// library carry one. Every element pattern here used `[^>]*>` for the start
// tag, which matches a self-closing tag -- so a pattern anchored on it ran to
// the next `</dc:subject>` and took dc:identifier, dc:language and dc:rights
// with it. Reading gave one garbage value for the field, and writing would
// have replaced those real elements with the new value.
//
// A self-closing element holds nothing, so the rule is that it is invisible:
// readers skip it and writers leave it alone.
func TestASelfClosingElementIsNotAnOpeningTag(t *testing.T) {
	const opf = `<package version="2.0" unique-identifier="bookid"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:opf="http://www.idpf.org/2007/opf">
<dc:title>Hard Times</dc:title>
<dc:creator>Charles Dickens</dc:creator>
<dc:subject/>
<dc:description/>
<dc:rights>NONE</dc:rights>
<dc:identifier id="bookid">9781101042199</dc:identifier>
<dc:language>en</dc:language>
</metadata></package>`

	// Reading: the empty elements report nothing, and the real ones are not
	// absorbed into them.
	inner, _, _, err := metadataInnerBlock([]byte(opf))
	if err != nil {
		t.Fatal(err)
	}
	if got := extractFirstTagValue(inner, "subject"); got != "" {
		t.Errorf("dc:subject = %q; a self-closing element has no value", got)
	}
	if got := extractFirstTagValue(inner, "description"); got != "" {
		t.Errorf("dc:description = %q; a self-closing element has no value", got)
	}
	if got := extractFirstTagValue(inner, "identifier"); got != "9781101042199" {
		t.Errorf("dc:identifier = %q; want the real element's value", got)
	}
	if got := extractFirstTagValue(inner, "language"); got != "en" {
		t.Errorf("dc:language = %q", got)
	}

	// Writing: adding a subject leaves every other element where it was.
	dir := t.TempDir()
	path := buildEPUBWithOPF(t, dir, "book.epub", opf)
	if _, err := UpdateEPUBMetadata(path, MetadataUpdate{
		Title:        "Hard Times",
		Subjects:     []string{"Classics"},
		DeclaredTags: map[string]int{"subject": 1},
	}); err != nil {
		t.Fatalf("a subject edit on a file with a self-closing element was refused: %v", err)
	}
	live, err := ExtractLiveMetadata(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(live.Subjects) != 1 || live.Subjects[0] != "Classics" {
		t.Errorf("subjects = %v; want exactly the one written", live.Subjects)
	}
	if live.Identifier != "9781101042199" {
		t.Errorf("identifier = %q; it was absorbed into the subject element", live.Identifier)
	}
	if live.Language != "en" {
		t.Errorf("language = %q; it was absorbed into the subject element", live.Language)
	}
	doc, err := readOPFFromEPUB(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(doc), "<dc:rights>NONE</dc:rights>") {
		t.Errorf("dc:rights was destroyed:\n%s", doc)
	}
	// And the empty elements are still there, untouched.
	for _, want := range []string{"<dc:subject/>", "<dc:description/>"} {
		if !strings.Contains(string(doc), want) {
			t.Errorf("%s was removed; a self-closing element should be left alone:\n%s", want, doc)
		}
	}
}

// gopds writes fields the EPUB 3.3 specification defines, and no reader's
// private conventions.
//
// Series was the exception: it was written as <meta name="calibre:series">,
// which is Calibre's own invention. Those fields are still READ -- 847 books
// in one library carry only them -- and they are never written and never
// removed, because what is already in someone's file is theirs. This pins the
// rule for every write path there is, so it cannot drift back.
func TestNoWritePathInventsACalibreField(t *testing.T) {
	const clean = `<package version="3.0" unique-identifier="bid"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:opf="http://www.idpf.org/2007/opf">
<dc:title>Oathbringer</dc:title>
<dc:creator opf:role="aut">Brandon Sanderson</dc:creator>
<dc:identifier id="bid">urn:isbn:9780765326379</dc:identifier>
<dc:language>en</dc:language>
</metadata></package>`

	for _, c := range []struct {
		name  string
		write func(t *testing.T, path string)
	}{
		{"the metadata writer", func(t *testing.T, path string) {
			if _, err := UpdateEPUBMetadata(path, MetadataUpdate{
				Title: "Oathbringer", Series: "The Stormlight Archive", SeriesIndex: "3",
			}); err != nil {
				t.Fatal(err)
			}
		}},
		{"the series writer", func(t *testing.T, path string) {
			if _, err := UpdateEPUBSeries(path, "The Stormlight Archive", "3"); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			path := buildEPUBWithOPF(t, dir, "book.epub", clean)
			c.write(t, path)

			doc, err := readOPFFromEPUB(path)
			if err != nil {
				t.Fatal(err)
			}
			got := string(doc)
			if strings.Contains(strings.ToLower(got), "calibre") {
				t.Errorf("a write invented a Calibre field:\n%s", got)
			}
			for _, want := range []string{
				`property="belongs-to-collection"`,
				`>The Stormlight Archive</meta>`,
				`property="collection-type">series</meta>`,
				`property="group-position">3</meta>`,
			} {
				if !strings.Contains(got, want) {
					t.Errorf("output missing the standard property %q:\n%s", want, got)
				}
			}
			// And it reads back, which is the point of writing it.
			live, err := ExtractLiveMetadata(path)
			if err != nil {
				t.Fatal(err)
			}
			if live.Series != "The Stormlight Archive" || live.SeriesIndex != "3" {
				t.Errorf("series reads back as %q #%q", live.Series, live.SeriesIndex)
			}
		})
	}

	// On a book that already carries Calibre's fields, they come out
	// untouched -- not updated, not deleted.
	t.Run("an existing calibre field is left exactly as it was", func(t *testing.T) {
		const withCalibre = `<package version="2.0" unique-identifier="bid"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
<dc:title>Question Quest</dc:title>
<dc:creator>Piers Anthony</dc:creator>
<dc:identifier id="bid">urn:isbn:9780380754915</dc:identifier>
<meta name="calibre:series" content="Xanth"/>
<meta name="calibre:series_index" content="14"/>
</metadata></package>`
		dir := t.TempDir()
		path := buildEPUBWithOPF(t, dir, "book.epub", withCalibre)
		if _, err := UpdateEPUBSeries(path, "Xanth Chronicles", "20"); err != nil {
			t.Fatal(err)
		}
		doc, err := readOPFFromEPUB(path)
		if err != nil {
			t.Fatal(err)
		}
		got := string(doc)
		for _, keep := range []string{
			`<meta name="calibre:series" content="Xanth"/>`,
			`<meta name="calibre:series_index" content="14"/>`,
		} {
			if !strings.Contains(got, keep) {
				t.Errorf("the write changed or removed %s:\n%s", keep, got)
			}
		}
		if !strings.Contains(got, `>Xanth Chronicles</meta>`) {
			t.Errorf("the new series was not written as a collection:\n%s", got)
		}
		live, err := ExtractLiveMetadata(path)
		if err != nil {
			t.Fatal(err)
		}
		if live.Series != "Xanth Chronicles" || live.SeriesIndex != "20" {
			t.Errorf("series reads back as %q #%q; the stale Calibre value is winning", live.Series, live.SeriesIndex)
		}
	})
}

// A write that never mentions the series must leave it alone.
//
// Writing the series as an EPUB 3 collection reintroduced, for this one field,
// the exact mistake that cost four releases on the Dublin Core elements: an
// empty value read as "delete this". The real-corpus sweep caught it on the
// third write of every book -- a declared subject edit, which says nothing
// about the series, was removing the collection and then being refused for
// orphaning its own refinements.
func TestAWriteThatDoesNotMentionTheSeriesKeepsIt(t *testing.T) {
	const opf = `<package version="3.0" unique-identifier="bid"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
<dc:title>Oathbringer</dc:title>
<dc:creator>Brandon Sanderson</dc:creator>
<dc:identifier id="bid">urn:isbn:9780765326379</dc:identifier>
<dc:subject>Fantasy</dc:subject>
<meta property="belongs-to-collection" id="c1">The Stormlight Archive</meta>
<meta refines="#c1" property="collection-type">series</meta>
<meta refines="#c1" property="group-position">3</meta>
</metadata></package>`
	dir := t.TempDir()
	path := buildEPUBWithOPF(t, dir, "book.epub", opf)

	// A subject edit. It says nothing about the series.
	if _, err := UpdateEPUBMetadata(path, MetadataUpdate{
		Title:        "Oathbringer",
		Subjects:     []string{"Fantasy", "Epic"},
		DeclaredTags: map[string]int{"subject": 2},
	}); err != nil {
		t.Fatalf("the write was refused: %v", err)
	}
	live, err := ExtractLiveMetadata(path)
	if err != nil {
		t.Fatal(err)
	}
	if live.Series != "The Stormlight Archive" || live.SeriesIndex != "3" {
		t.Errorf("series = %q #%q after a subject edit; it should be untouched", live.Series, live.SeriesIndex)
	}

	// And a declared clear still works, taking the refinements with it.
	if _, err := UpdateEPUBMetadata(path, MetadataUpdate{
		Title:        "Oathbringer",
		DeclaredTags: map[string]int{"series": 0},
	}); err != nil {
		t.Fatalf("a declared series clear was refused: %v", err)
	}
	doc, err := readOPFFromEPUB(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"belongs-to-collection", `refines="#c1"`} {
		if strings.Contains(string(doc), gone) {
			t.Errorf("%q survived a declared clear:\n%s", gone, doc)
		}
	}
}

// The refines rule distinguishes an orphan from a pair removed together.
func TestOrphanedRefinesAreRefusedButPairedRemovalIsNot(t *testing.T) {
	before := summariseOPF([]byte(`<package><metadata>` +
		`<dc:title id="t1">T</dc:title>` +
		`<meta refines="#t1" property="file-as">T</meta>` +
		`<meta property="belongs-to-collection" id="c1">S</meta>` +
		`<meta refines="#c1" property="group-position">1</meta>` +
		`</metadata></package>`))

	// The collection and its refinement go together: allowed.
	paired := summariseOPF([]byte(`<package><metadata>` +
		`<dc:title id="t1">T</dc:title>` +
		`<meta refines="#t1" property="file-as">T</meta>` +
		`</metadata></package>`))
	if err := paired.regressionAgainst(before, map[string]int{"series": 0}); err != nil {
		t.Errorf("a collection removed with its own refinement was refused: %v", err)
	}

	// The element goes, the refinement stays: an orphan, which is the
	// corruption this check exists for.
	orphan := summariseOPF([]byte(`<package><metadata>` +
		`<dc:title id="t1">T</dc:title>` +
		`<meta refines="#t1" property="file-as">T</meta>` +
		`<meta refines="#c1" property="group-position">1</meta>` +
		`</metadata></package>`))
	if err := orphan.regressionAgainst(before, map[string]int{"series": 0}); err == nil {
		t.Error("a refines pointing at nothing was accepted")
	}

	// The refinement is stripped off an element that is still there: a loss.
	stripped := summariseOPF([]byte(`<package><metadata>` +
		`<dc:title id="t1">T</dc:title>` +
		`<meta property="belongs-to-collection" id="c1">S</meta>` +
		`<meta refines="#c1" property="group-position">1</meta>` +
		`</metadata></package>`))
	if err := stripped.regressionAgainst(before, nil); err == nil {
		t.Error("a refinement deleted off a surviving element was accepted")
	}
}

// A book that arrives with a refines already pointing at nothing stays
// editable. The contract is no worse than before, not valid: a fault the file
// came with must not make it permanently read-only.
//
// Tightening the refines rule broke this for a moment, and the existing suite
// caught it. Pinned here too, next to the rule it constrains.
func TestAPreExistingOrphanDoesNotMakeABookReadOnly(t *testing.T) {
	broken := `<package version="3.0" unique-identifier="bid"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
<dc:title>Already Broken</dc:title>
<dc:creator>Someone</dc:creator>
<dc:identifier id="bid">x</dc:identifier>
<meta refines="#nothing-points-here" property="file-as">Broken, Already</meta>
</metadata></package>`
	dir := t.TempDir()
	path := buildEPUBWithOPF(t, dir, "book.epub", broken)

	if _, err := UpdateEPUBMetadata(path, MetadataUpdate{
		Title: "Already Broken", Series: "A Series", SeriesIndex: "1",
	}); err != nil {
		t.Fatalf("a book that arrived with a dangling refines was made uneditable: %v", err)
	}
	live, err := ExtractLiveMetadata(path)
	if err != nil {
		t.Fatal(err)
	}
	if live.Series != "A Series" {
		t.Errorf("series = %q; the edit did not land", live.Series)
	}
	// The fault is carried forward, not silently tidied away.
	doc, err := readOPFFromEPUB(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(doc), `refines="#nothing-points-here"`) {
		t.Error("the write removed the pre-existing fault instead of leaving it alone")
	}
}

// Title normalisation is read-side only. The file keeps what it says.
//
// The catalogue strips an "-eARC" suffix so a shelf of advance copies reads
// like books, and resolves an EPUB3 subtitle so 102 books stop being called
// "A Novel". None of that is written: a cleaned title in the catalogue and an
// untouched dc:title in the file is the intended state, and a write happens
// only when someone edits the metadata and says so.
func TestNormalisationNeverReachesAWrite(t *testing.T) {
	const opf = `<package version="3.0" unique-identifier="bid"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
<dc:title id="maintitle">Beginnings-eARC</dc:title>
<dc:title id="subtitle">An Anthology</dc:title>
<meta property="title-type" refines="#maintitle">main</meta>
<meta property="title-type" refines="#subtitle">subtitle</meta>
<dc:creator>David Weber</dc:creator>
<dc:identifier id="bid">urn:isbn:9781451638240</dc:identifier>
<dc:description>Stories of the Honorverse.</dc:description>
</metadata></package>`
	dir := t.TempDir()
	path := buildEPUBWithOPF(t, dir, "book.epub", opf)

	// What the catalogue shows: normalised.
	meta, err := ExtractMetadata(path)
	if err != nil {
		t.Fatal(err)
	}
	shown := normalize.Title(meta.Title, "", "")
	if shown.Title != "Beginnings" {
		t.Errorf("the catalogue would show %q; want the work's name", shown.Title)
	}

	// What the editor shows: the file.
	live, err := ExtractLiveMetadata(path)
	if err != nil {
		t.Fatal(err)
	}
	if live.Title != "Beginnings-eARC" {
		t.Errorf("the editor shows %q; it must show what the file says", live.Title)
	}

	// A write that does not mention the title leaves it alone, suffix and all.
	if _, err := UpdateEPUBMetadata(path, MetadataUpdate{
		Title:        live.Title,
		Series:       "Honorverse",
		SeriesIndex:  "1",
		DeclaredTags: map[string]int{},
	}); err != nil {
		t.Fatalf("write refused: %v", err)
	}
	doc, err := readOPFFromEPUB(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(doc), `<dc:title id="maintitle">Beginnings-eARC</dc:title>`) {
		t.Errorf("a write replaced the file's title with the normalised one:\n%s", doc)
	}
	if !strings.Contains(string(doc), `<dc:title id="subtitle">An Anthology</dc:title>`) {
		t.Errorf("the subtitle was lost:\n%s", doc)
	}

	// And an edit writes exactly what the editor was given -- no more, no less.
	if _, err := UpdateEPUBMetadata(path, MetadataUpdate{Title: "Beginnings"}); err != nil {
		t.Fatalf("an explicit title edit was refused: %v", err)
	}
	doc, err = readOPFFromEPUB(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(doc), `<dc:title id="maintitle">Beginnings</dc:title>`) {
		t.Errorf("the edited title did not land:\n%s", doc)
	}
	live, err = ExtractLiveMetadata(path)
	if err != nil {
		t.Fatal(err)
	}
	if live.Description != "Stories of the Honorverse." {
		t.Errorf("description = %q; the title edit damaged another field", live.Description)
	}
}
