package scanner

import (
	"strings"
	"testing"
)

// The shapes below are the damage found on a real 3,825-book library: elements
// deleted by a writer that removed every occurrence and appended one.
const refOPF = `<package version="2.0" unique-identifier="uuid_id"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:opf="http://www.idpf.org/2007/opf">
<dc:title>ride proud, rebel!</dc:title>
<dc:creator opf:role="aut" opf:file-as="Norton, Andre">Andre Norton</dc:creator>
<dc:identifier id="uuid_id" opf:scheme="uuid">abc-123</dc:identifier>
<dc:language>ar-SA</dc:language>
<dc:language>en-US</dc:language>
<dc:date opf:event="publication">2014-01-30</dc:date>
<dc:date opf:event="modification">2020-01-01</dc:date>
<dc:description>Paragraph one.</dc:description>
<dc:description>Paragraph two.</dc:description>
<dc:description>Paragraph three.</dc:description>
<dc:publisher>Open Road</dc:publisher>
<dc:subject>Westerns</dc:subject>
</metadata><manifest/></package>`

// damaged keeps one of each repeated field, and has had its title normalised
// and its author canonicalised -- intended work that must survive the restore.
const damagedOPF = `<package version="2.0" unique-identifier="uuid_id"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:opf="http://www.idpf.org/2007/opf">
<dc:title>Ride Proud, Rebel!</dc:title>
<dc:creator opf:role="aut" opf:file-as="Norton, Andre">Andre Norton</dc:creator>
<dc:identifier id="uuid_id" opf:scheme="uuid">abc-123</dc:identifier>
<dc:language>ar-SA</dc:language>
<dc:date>2020-01-01</dc:date>
<dc:description>Paragraph one.</dc:description>
<dc:publisher>Open Road</dc:publisher>
<dc:subject>Westerns</dc:subject>
<dc:subject>Fiction</dc:subject>
</metadata><manifest/></package>`

func TestPlanMetadataRestoreFindsEveryDeletedElement(t *testing.T) {
	dir := t.TempDir()
	cur := buildEPUBWithOPF(t, dir, "cur.epub", damagedOPF)
	ref := buildEPUBWithOPF(t, dir, "ref.epub", refOPF)

	plan, err := PlanMetadataRestore(cur, ref)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, e := range plan.Elements {
		got[e.Tag+"="+e.Value] = true
	}
	for _, want := range []string{
		"language=en-US",
		"date=2014-01-30",
		"description=Paragraph two.",
		"description=Paragraph three.",
	} {
		if !got[want] {
			t.Errorf("plan missed %s\n  plan: %+v", want, plan.Elements)
		}
	}
	// The normalised title and the added subject must not be proposed for
	// restore -- they are intended, not damage.
	for k := range got {
		if strings.HasPrefix(k, "title=") {
			t.Errorf("plan would revert the normalised title: %s", k)
		}
	}
	// dc:date lost its opf:event attribute on the survivor.
	foundAttr := false
	for _, a := range plan.Attributes {
		if a.Tag == "date" && a.Value == "2020-01-01" && strings.Contains(a.To, "opf:event") {
			foundAttr = true
		}
	}
	if !foundAttr {
		t.Errorf("plan missed the stripped opf:event on dc:date: %+v", plan.Attributes)
	}
}

func TestRestoreMetadataPutsElementsBackWithoutRevertingIntendedWork(t *testing.T) {
	dir := t.TempDir()
	cur := buildEPUBWithOPF(t, dir, "cur.epub", damagedOPF)
	ref := buildEPUBWithOPF(t, dir, "ref.epub", refOPF)

	if _, err := RestoreMetadataFrom(cur, ref); err != nil {
		t.Fatal(err)
	}
	doc, err := readOPFFromEPUB(cur)
	if err != nil {
		t.Fatal(err)
	}
	out := string(doc)

	// restored
	for _, want := range []string{"en-US", "2014-01-30", "Paragraph two.", "Paragraph three."} {
		if !strings.Contains(out, want) {
			t.Errorf("restore did not put back %q:\n%s", want, out)
		}
	}
	// intended work preserved
	if !strings.Contains(out, "<dc:title>Ride Proud, Rebel!</dc:title>") {
		t.Errorf("normalised title was reverted:\n%s", out)
	}
	if strings.Contains(out, "ride proud, rebel!") {
		t.Errorf("the old lowercase title came back:\n%s", out)
	}
	if !strings.Contains(out, "<dc:subject>Fiction</dc:subject>") {
		t.Errorf("the subject added after the reference was taken is gone:\n%s", out)
	}
	// attributes recovered
	if !strings.Contains(out, `opf:event="modification"`) {
		t.Errorf("stripped opf:event was not recovered:\n%s", out)
	}
	// counts
	for tag, want := range map[string]int{"language": 2, "date": 2, "description": 3, "subject": 2} {
		if n := len(parseDCElements(out, tag)); n != want {
			t.Errorf("dc:%s count = %d, want %d:\n%s", tag, n, want, out)
		}
	}
}

// The restore is itself a write, so it must pass the same guard.
func TestRestoreIsItselfGuarded(t *testing.T) {
	dir := t.TempDir()
	cur := buildEPUBWithOPF(t, dir, "cur.epub", damagedOPF)
	ref := buildEPUBWithOPF(t, dir, "ref.epub", refOPF)
	before := summariseOPF([]byte(damagedOPF))

	if _, err := RestoreMetadataFrom(cur, ref); err != nil {
		t.Fatal(err)
	}
	doc, _ := readOPFFromEPUB(cur)
	if reg := summariseOPF(doc).regressionAgainst(before, nil); reg != nil {
		t.Errorf("the restore lost something: %v", reg)
	}
}

// Running it twice must not duplicate anything.
func TestRestoreIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	cur := buildEPUBWithOPF(t, dir, "cur.epub", damagedOPF)
	ref := buildEPUBWithOPF(t, dir, "ref.epub", refOPF)

	if _, err := RestoreMetadataFrom(cur, ref); err != nil {
		t.Fatal(err)
	}
	first, _ := readOPFFromEPUB(cur)
	plan, err := PlanMetadataRestore(cur, ref)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Needed() {
		t.Errorf("second pass still wants changes: %+v %+v", plan.Elements, plan.Attributes)
	}
	if _, err := RestoreMetadataFrom(cur, ref); err != nil {
		t.Fatal(err)
	}
	second, _ := readOPFFromEPUB(cur)
	if string(first) != string(second) {
		t.Error("a second restore changed the file again")
	}
}

// An undamaged book must be left completely alone.
func TestRestoreLeavesAnUndamagedBookUntouched(t *testing.T) {
	dir := t.TempDir()
	cur := buildEPUBWithOPF(t, dir, "cur.epub", refOPF)
	ref := buildEPUBWithOPF(t, dir, "ref.epub", refOPF)
	plan, err := PlanMetadataRestore(cur, ref)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Needed() {
		t.Errorf("identical files should need no restore: %+v", plan)
	}
}

func TestReferenceForRefusesToEscapeTheReferenceRoot(t *testing.T) {
	if _, ok := ReferenceFor("/share/Books", "/share/backup", "/etc/passwd"); ok {
		t.Error("accepted a path outside the library")
	}
	if _, ok := ReferenceFor("/share/Books", "/share/backup", "/share/Books/../../etc/x.epub"); ok {
		t.Error("accepted a traversal")
	}
}

// Recovering a stripped attribute must MERGE, never substitute.
//
// A real book had <dc:identifier id="bookid"> in the library and
// <dc:identifier opf:scheme="ISBN"> in the backup. Adopting the backup's open
// tag because it carried more attributes destroyed the id that
// <package unique-identifier> resolves to, and the write guard refused the
// result -- which is the only reason it was noticed before it reached a file.
func TestRestoreMergesAttributesRatherThanSubstituting(t *testing.T) {
	const ref = `<package version="2.0" unique-identifier="bookid"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:opf="http://www.idpf.org/2007/opf">
<dc:title>T</dc:title>
<dc:identifier opf:scheme="ISBN">9781605425917</dc:identifier>
<dc:language>en-US</dc:language>
<dc:language>en-GB</dc:language>
</metadata><manifest><item id="ch" href="c.xhtml" media-type="application/xhtml+xml"/></manifest></package>`
	// the library copy kept the id but lost the scheme, and lost a language
	const cur = `<package version="2.0" unique-identifier="bookid"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:opf="http://www.idpf.org/2007/opf">
<dc:title>T</dc:title>
<dc:identifier id="bookid">9781605425917</dc:identifier>
<dc:language>en-US</dc:language>
</metadata><manifest><item id="ch" href="c.xhtml" media-type="application/xhtml+xml"/></manifest></package>`

	dir := t.TempDir()
	c := buildEPUBWithOPF(t, dir, "cur.epub", cur)
	r := buildEPUBWithOPF(t, dir, "ref.epub", ref)

	if _, err := RestoreMetadataFrom(c, r); err != nil {
		t.Fatalf("restore refused: %v", err)
	}
	doc, err := readOPFFromEPUB(c)
	if err != nil {
		t.Fatal(err)
	}
	out := string(doc)
	if !strings.Contains(out, `id="bookid"`) {
		t.Errorf("the id that unique-identifier resolves to was destroyed:\n%s", out)
	}
	if !strings.Contains(out, `opf:scheme="ISBN"`) {
		t.Errorf("the stripped scheme was not recovered:\n%s", out)
	}
	if !strings.Contains(out, "en-GB") {
		t.Errorf("the deleted language was not restored:\n%s", out)
	}
}

func TestMergeOpenTagKeepsWhatIsAlreadyThere(t *testing.T) {
	for _, c := range []struct{ name, cur, ref, want string }{
		{"adds a missing attribute",
			`<dc:identifier id="x">`, `<dc:identifier opf:scheme="ISBN">`,
			`<dc:identifier id="x" opf:scheme="ISBN">`},
		{"never drops an existing one",
			`<dc:identifier id="x" opf:scheme="uuid">`, `<dc:identifier opf:scheme="ISBN">`,
			`<dc:identifier id="x" opf:scheme="uuid">`},
		{"ignores empty reference values",
			`<dc:date>`, `<dc:date opf:event="">`, `<dc:date>`},
		{"handles a self-closing tag",
			`<meta name="cover"/>`, `<meta name="cover" content="c"/>`,
			`<meta name="cover" content="c"/>`},
		{"no change when nothing to add",
			`<dc:title id="t">`, `<dc:title>`, `<dc:title id="t">`},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := mergeOpenTag(c.cur, c.ref); got != c.want {
				t.Errorf("mergeOpenTag(%q, %q)\n got: %q\nwant: %q", c.cur, c.ref, got, c.want)
			}
		})
	}
}

// A repair must restore what is gone, not re-multiply what is still there.
//
// The planner counted copies: a reference holding the same dc:date twice
// against a library holding it once read as a lost element, so the repair
// would add a redundant one and report a recovery. Five books in a 3,840-book
// library are in that state. It also contradicts the writer, which drops a
// repeated value on purpose -- so a write and a repair would have undone each
// other indefinitely.
func TestARepairIgnoresADuplicateItCannotHaveLost(t *testing.T) {
	dir := t.TempDir()
	const withDupe = `<package version="2.0" unique-identifier="bid"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
<dc:title>The Old Curiosity Shop</dc:title>
<dc:creator>Charles Dickens</dc:creator>
<dc:identifier id="bid">9780141439723</dc:identifier>
<dc:date>2012-05-19</dc:date>
<dc:date>2012-05-19</dc:date>
</metadata></package>`
	const single = `<package version="2.0" unique-identifier="bid"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
<dc:title>The Old Curiosity Shop</dc:title>
<dc:creator>Charles Dickens</dc:creator>
<dc:identifier id="bid">9780141439723</dc:identifier>
<dc:date>2012-05-19</dc:date>
</metadata></package>`

	reference := buildEPUBWithOPF(t, dir, "ref.epub", withDupe)
	current := buildEPUBWithOPF(t, dir, "cur.epub", single)

	plan, err := PlanMetadataRestore(current, reference)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range plan.Elements {
		t.Errorf("planned to restore %s=%q, which the file already holds", e.Tag, e.Value)
	}

	// But a value that is genuinely gone is still restored.
	const lostOne = `<package version="2.0" unique-identifier="bid"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
<dc:title>The Old Curiosity Shop</dc:title>
<dc:creator>Charles Dickens</dc:creator>
<dc:identifier id="bid">9780141439723</dc:identifier>
<dc:date>2012-05-19</dc:date>
<dc:date>1841-01-01</dc:date>
</metadata></package>`
	refTwo := buildEPUBWithOPF(t, dir, "ref2.epub", lostOne)
	plan, err = PlanMetadataRestore(current, refTwo)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Elements) != 1 || plan.Elements[0].Value != "1841-01-01" {
		t.Fatalf("plan = %+v; want the one date the file really lost", plan.Elements)
	}
}
