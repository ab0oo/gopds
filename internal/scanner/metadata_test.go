// SPDX-License-Identifier: MIT

package scanner

import (
	"archive/zip"
	"bytes"
	"image"
	"image/jpeg"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A co-authored book must keep every contributor when its primary author is
// edited. Replacing all <dc:creator> elements used to drop the second author.
func TestRewriteOPFMetadataKeepsCoAuthors(t *testing.T) {
	const opf = `<package><metadata xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:opf="http://www.idpf.org/2007/opf">
<dc:title>The California Voodoo Game</dc:title>
<dc:creator opf:role="aut" opf:file-as="Niven, Larry">Larry Niven</dc:creator>
<dc:creator opf:role="aut" opf:file-as="Barnes, Steven">Steven Barnes</dc:creator>
</metadata><manifest><item id="a" href="a.xhtml"/></manifest></package>`

	out, err := rewriteOPFMetadata([]byte(opf), MetadataUpdate{
		Title:    "The California Voodoo Game",
		Creator:  "Larry Niven",
		Subjects: []string{"Fiction"},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)

	if !strings.Contains(got, `>Steven Barnes</dc:creator>`) {
		t.Errorf("co-author was dropped:\n%s", got)
	}
	if n := strings.Count(got, "<dc:creator"); n != 2 {
		t.Errorf("expected 2 creators, got %d:\n%s", n, got)
	}
	// The primary element keeps its attributes rather than being rebuilt bare.
	if !strings.Contains(got, `<dc:creator opf:role="aut" opf:file-as="Niven, Larry">Larry Niven</dc:creator>`) {
		t.Errorf("primary creator lost its attributes:\n%s", got)
	}
	if !strings.Contains(got, `<dc:subject>Fiction</dc:subject>`) {
		t.Errorf("subjects were not written:\n%s", got)
	}
}

// Editing the primary author rewrites only the first creator.
func TestRewriteOPFMetadataRenamesPrimaryAuthorOnly(t *testing.T) {
	const opf = `<package><metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
<dc:title>Wilderness</dc:title>
<dc:creator>Zelazny, Roger</dc:creator>
<dc:creator>Gerald Hausman</dc:creator>
</metadata><manifest/></package>`

	out, err := rewriteOPFMetadata([]byte(opf), MetadataUpdate{
		Title:   "Wilderness",
		Creator: "Roger Zelazny",
	})
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	if !strings.Contains(got, `<dc:creator>Roger Zelazny</dc:creator>`) {
		t.Errorf("primary author not rewritten:\n%s", got)
	}
	if !strings.Contains(got, `<dc:creator>Gerald Hausman</dc:creator>`) {
		t.Errorf("second creator was lost:\n%s", got)
	}
	if strings.Contains(got, "Zelazny, Roger") {
		t.Errorf("old primary author survived:\n%s", got)
	}
}

// An ISBN and the reader's UUID commonly sit side by side. Writing the primary
// identifier must not delete the other.
func TestRewriteOPFMetadataKeepsSecondaryIdentifiers(t *testing.T) {
	const opf = `<package><metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
<dc:title>Apt Pupil</dc:title>
<dc:creator>Stephen King</dc:creator>
<dc:identifier id="ISBN">0451197127</dc:identifier>
<dc:identifier id="uuid_id">890c99dd-fdb2-4a7d-89bb-fdfae6f54de1</dc:identifier>
</metadata><manifest/></package>`

	out, err := rewriteOPFMetadata([]byte(opf), MetadataUpdate{
		Title:      "Apt Pupil",
		Creator:    "Stephen King",
		Identifier: "0451197127",
	})
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	if n := strings.Count(got, "<dc:identifier"); n != 2 {
		t.Errorf("expected 2 identifiers, got %d:\n%s", n, got)
	}
	if !strings.Contains(got, `890c99dd-fdb2-4a7d-89bb-fdfae6f54de1`) {
		t.Errorf("uuid identifier was dropped:\n%s", got)
	}
	if !strings.Contains(got, `<dc:identifier id="ISBN">0451197127</dc:identifier>`) {
		t.Errorf("primary identifier lost its id attribute:\n%s", got)
	}
}

// A book with no creator at all still gets one appended.
func TestRewriteOPFMetadataAddsMissingCreator(t *testing.T) {
	const opf = `<package><metadata><dc:title>Anonymous</dc:title></metadata><manifest/></package>`
	out, err := rewriteOPFMetadata([]byte(opf), MetadataUpdate{Title: "Anonymous", Creator: "A. Writer"})
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	if !strings.Contains(got, `<dc:creator>A. Writer</dc:creator>`) {
		t.Errorf("creator not appended:\n%s", got)
	}
	if !strings.HasSuffix(got, `</metadata><manifest/></package>`) {
		t.Errorf("content after the metadata block was damaged:\n%s", got)
	}
}

// An empty primary value is "no opinion", not "delete the contributors".
func TestSetPrimaryTagEmptyValueKeepsExisting(t *testing.T) {
	in := []byte(`<dc:creator>Larry Niven</dc:creator><dc:creator>Steven Barnes</dc:creator>`)
	out, changed := setPrimaryTag(in, "creator", "   ", false)
	if changed {
		t.Error("empty value should not report a change")
	}
	if string(out) != string(in) {
		t.Errorf("metadata was modified:\n%s", out)
	}
}

// Namespace-free OPFs are still handled.
func TestSetPrimaryTagPlainTagName(t *testing.T) {
	in := []byte(`<creator>Old Name</creator><creator>Keep Me</creator>`)
	out, changed := setPrimaryTag(in, "creator", "New Name", false)
	if !changed {
		t.Error("expected a change")
	}
	got := string(out)
	if !strings.Contains(got, "<creator>New Name</creator>") || !strings.Contains(got, "<creator>Keep Me</creator>") {
		t.Errorf("unexpected output:\n%s", got)
	}
}

// The caller's buffer must not be aliased or mutated.
func TestSetPrimaryTagDoesNotMutateInput(t *testing.T) {
	const orig = `<dc:creator>Larry Niven</dc:creator><dc:creator>Steven Barnes</dc:creator>`
	in := []byte(orig)
	if _, changed := setPrimaryTag(in, "creator", "L. Niven", false); !changed {
		t.Error("expected a change")
	}
	if string(in) != orig {
		t.Errorf("input buffer was modified:\n%s", in)
	}
}

// XML-significant characters in a name must be escaped, not injected raw.
func TestSetPrimaryTagEscapesValue(t *testing.T) {
	in := []byte(`<dc:creator>Plain</dc:creator>`)
	out, _ := setPrimaryTag(in, "creator", `Ben & Jerry <aut>`, false)
	got := string(out)
	if strings.Contains(got, "Ben & Jerry <aut>") {
		t.Errorf("value was not escaped:\n%s", got)
	}
	if !strings.Contains(got, "&amp;") {
		t.Errorf("expected an escaped ampersand:\n%s", got)
	}
}

// End-to-end through the real zip rewrite: a co-authored EPUB on disk must
// come back out with both creators and the new subjects.
func TestUpdateEPUBMetadataPreservesCoAuthorsOnDisk(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "book.epub")

	const opf = `<?xml version="1.0"?>
<package xmlns="http://www.idpf.org/2007/opf" xmlns:opf="http://www.idpf.org/2007/opf" version="2.0" unique-identifier="uuid_id">
<metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
<dc:title>Dream Park</dc:title>
<dc:creator opf:role="aut" opf:file-as="Niven, Larry">Larry Niven</dc:creator>
<dc:creator opf:role="aut" opf:file-as="Barnes, Steven">Steven Barnes</dc:creator>
<dc:identifier id="uuid_id">abc-123</dc:identifier>
<dc:language>en</dc:language>
</metadata>
<manifest><item id="t" href="t.xhtml" media-type="application/xhtml+xml"/></manifest>
<spine><itemref idref="t"/></spine>
</package>`

	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, body := range map[string]string{
		"mimetype":               "application/epub+zip",
		"META-INF/container.xml": `<?xml version="1.0"?><container xmlns="urn:oasis:names:tc:opendocument:xmlns:container" version="1.0"><rootfiles><rootfile full-path="content.opf" media-type="application/oebps-package+xml"/></rootfiles></container>`,
		"content.opf":            opf,
		"t.xhtml":                `<html><body><p>text</p></body></html>`,
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := UpdateEPUBMetadata(path, MetadataUpdate{
		Title:       "Dream Park",
		Creator:     "Larry Niven",
		Language:    "en",
		Identifier:  "abc-123",
		Description: "A murder in a theme park.",
		Subjects:    []string{"Fiction", "Science Fiction"},
	}); err != nil {
		t.Fatal(err)
	}

	zr, err := zip.OpenReader(path)
	if err != nil {
		t.Fatalf("rewritten epub is not a readable zip: %v", err)
	}
	defer zr.Close()

	var got string
	names := map[string]bool{}
	for _, zf := range zr.File {
		names[zf.Name] = true
		if zf.Name == "content.opf" {
			rc, err := zf.Open()
			if err != nil {
				t.Fatal(err)
			}
			b, err := io.ReadAll(rc)
			rc.Close()
			if err != nil {
				t.Fatal(err)
			}
			got = string(b)
		}
	}

	for _, want := range []string{"mimetype", "META-INF/container.xml", "content.opf", "t.xhtml"} {
		if !names[want] {
			t.Errorf("entry %q missing from rewritten epub", want)
		}
	}
	if strings.Count(got, "<dc:creator") != 2 {
		t.Errorf("expected both creators to survive:\n%s", got)
	}
	if !strings.Contains(got, ">Steven Barnes</dc:creator>") {
		t.Errorf("co-author lost:\n%s", got)
	}
	if !strings.Contains(got, "<dc:subject>Science Fiction</dc:subject>") {
		t.Errorf("subjects not written:\n%s", got)
	}
	if !strings.Contains(got, "A murder in a theme park.") {
		t.Errorf("description not written:\n%s", got)
	}
}

// An explicit contributor list replaces the whole set, keeping the primary
// element's attributes and writing the rest in order.
func TestRewriteOPFMetadataExplicitCreatorList(t *testing.T) {
	const opf = `<package><metadata xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:opf="http://www.idpf.org/2007/opf">
<dc:title>Wilderness</dc:title>
<dc:creator opf:role="aut" opf:file-as="Zelazny, Roger">Roger Zelazny</dc:creator>
<dc:creator>Gerald Hausman</dc:creator>
<dc:creator>Someone Removed</dc:creator>
</metadata><manifest/></package>`

	out, err := rewriteOPFMetadata([]byte(opf), MetadataUpdate{
		Title:    "Wilderness",
		Creators: []string{"Roger Zelazny", "Gerald Hausman"},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	if n := strings.Count(got, "<dc:creator"); n != 2 {
		t.Errorf("expected exactly 2 creators, got %d:\n%s", n, got)
	}
	if strings.Contains(got, "Someone Removed") {
		t.Errorf("dropped creator survived:\n%s", got)
	}
	if !strings.Contains(got, `opf:file-as="Zelazny, Roger">Roger Zelazny</dc:creator>`) {
		t.Errorf("primary attributes lost:\n%s", got)
	}
	if !strings.Contains(got, "Gerald Hausman") {
		t.Errorf("second creator missing:\n%s", got)
	}
}

func TestSetPrimaryTagListDeduplicatesAndAppends(t *testing.T) {
	in := []byte(`<dc:identifier id="ISBN">111</dc:identifier>`)
	out, changed := setPrimaryTagList(in, "identifier", []string{"999", "999", "uuid-abc"}, false)
	if !changed {
		t.Fatal("expected a change")
	}
	got := string(out)
	if n := strings.Count(got, "<dc:identifier"); n != 2 {
		t.Errorf("expected 2 identifiers, got %d:\n%s", n, got)
	}
	if !strings.Contains(got, `<dc:identifier id="ISBN">999</dc:identifier>`) {
		t.Errorf("primary not rewritten in place:\n%s", got)
	}
	if !strings.Contains(got, "uuid-abc") {
		t.Errorf("appended identifier missing:\n%s", got)
	}
}

// An all-empty list is "no opinion" and must not wipe the existing elements.
func TestSetPrimaryTagListEmptyKeepsExisting(t *testing.T) {
	in := []byte(`<dc:creator>Keep</dc:creator>`)
	out, changed := setPrimaryTagList(in, "creator", []string{"", "  "}, false)
	if changed {
		t.Error("empty list should not report a change")
	}
	if string(out) != string(in) {
		t.Errorf("metadata was modified:\n%s", out)
	}
}

// The library file's permission bits must survive a rewrite, or a bulk run
// locks every other reader out of the library.
func TestUpdateEPUBMetadataPreservesFileMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mode.epub")
	writeMinimalEPUB(t, path, `<dc:title>Mode</dc:title><dc:creator>A</dc:creator>`)

	if err := os.Chmod(path, 0o664); err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateEPUBMetadata(path, MetadataUpdate{Title: "Mode", Creator: "A", Subjects: []string{"X"}}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o664 {
		t.Errorf("mode not preserved: want 0664, got %#o", got)
	}
}

func TestWriteCoverBytesToEPUBPreservesFileMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cover.epub")
	writeMinimalEPUB(t, path, `<dc:title>Cov</dc:title><dc:creator>A</dc:creator>`)
	if err := os.Chmod(path, 0o666); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 60, 90))
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	if err := WriteCoverBytesToEPUB(path, buf.Bytes()); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o666 {
		t.Errorf("mode not preserved: want 0666, got %#o", got)
	}
}

// writeMinimalEPUB builds the smallest EPUB the scanner will accept.
func writeMinimalEPUB(t *testing.T, path, metadataInner string) {
	t.Helper()
	opf := `<?xml version="1.0"?>
<package xmlns="http://www.idpf.org/2007/opf" version="2.0" unique-identifier="u">
<metadata xmlns:dc="http://purl.org/dc/elements/1.1/">` + metadataInner + `</metadata>
<manifest><item id="t" href="t.xhtml" media-type="application/xhtml+xml"/></manifest>
<spine><itemref idref="t"/></spine>
</package>`
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, body := range map[string]string{
		"mimetype":               "application/epub+zip",
		"META-INF/container.xml": `<?xml version="1.0"?><container xmlns="urn:oasis:names:tc:opendocument:xmlns:container" version="1.0"><rootfiles><rootfile full-path="content.opf" media-type="application/oebps-package+xml"/></rootfiles></container>`,
		"content.opf":            opf,
		"t.xhtml":                `<html><body><p>t</p></body></html>`,
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// The production bug these cover: a write that only changed subjects still
// round-tripped the identifier list back through setPrimaryTagList, which
// re-emitted every non-primary element bare. 268 books in a real library ended
// up with <package unique-identifier> pointing at an id that no longer existed.
//
// The pre-existing test asserted only that the secondary element's VALUE still
// appeared somewhere in the output, which a bare element satisfies. These
// assert the whole element.

func TestSetPrimaryTagListKeepsAttributesOnEveryElement(t *testing.T) {
	const opf = `<package unique-identifier="uuid_id"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:opf="http://www.idpf.org/2007/opf">
<dc:identifier opf:scheme="ISBN">9781950165766</dc:identifier>
<dc:identifier opf:scheme="MOBI-ASIN">B07YK8GNDT</dc:identifier>
<dc:identifier id="uuid_id" opf:scheme="uuid">88b2c5f6-7dc5-4bc5-830a-15877c250ccc</dc:identifier>
</metadata><manifest/></package>`

	// Exactly what the apply path does: hand the parsed values straight back.
	out, _ := setPrimaryTagList([]byte(opf), "identifier",
		[]string{"9781950165766", "B07YK8GNDT", "88b2c5f6-7dc5-4bc5-830a-15877c250ccc"}, false)
	got := string(out)

	for _, want := range []string{
		`<dc:identifier opf:scheme="ISBN">9781950165766</dc:identifier>`,
		`<dc:identifier opf:scheme="MOBI-ASIN">B07YK8GNDT</dc:identifier>`,
		`<dc:identifier id="uuid_id" opf:scheme="uuid">88b2c5f6-7dc5-4bc5-830a-15877c250ccc</dc:identifier>`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("element lost its attributes.\nwant: %s\ngot:\n%s", want, got)
		}
	}
}

// <package unique-identifier="X"> is only valid while some dc:identifier
// carries id="X". Nothing asserted that before.
func TestRewriteOPFMetadataKeepsUniqueIdentifierResolvable(t *testing.T) {
	const opf = `<package unique-identifier="uuid_id"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:opf="http://www.idpf.org/2007/opf">
<dc:title>Wherever You Are</dc:title>
<dc:creator>Krista Ritchie</dc:creator>
<dc:identifier opf:scheme="ISBN">9781950165766</dc:identifier>
<dc:identifier id="uuid_id" opf:scheme="uuid">88b2c5f6-7dc5-4bc5-830a-15877c250ccc</dc:identifier>
<dc:identifier opf:scheme="calibre">88b2c5f6-7dc5-4bc5-830a-15877c250ccc</dc:identifier>
</metadata><manifest/></package>`

	parsed := extractAllTagValues([]byte(opf), "identifier")
	out, err := rewriteOPFMetadata([]byte(opf), MetadataUpdate{
		Title:       "Wherever You Are",
		Creator:     "Krista Ritchie",
		Identifiers: parsed,
		Subjects:    []string{"Romance", "Fiction"},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)

	uid := regexp.MustCompile(`unique-identifier="([^"]+)"`).FindStringSubmatch(got)
	if uid == nil {
		t.Fatalf("package lost its unique-identifier:\n%s", got)
	}
	if !regexp.MustCompile(`<dc:identifier[^>]*\bid="` + regexp.QuoteMeta(uid[1]) + `"`).MatchString(got) {
		t.Errorf("unique-identifier %q resolves to nothing -- invalid OPF:\n%s", uid[1], got)
	}
	// The uuid/calibre pair shares a value; reading collapses it, so a rewrite
	// driven by the parsed list must not delete the second element.
	if n := strings.Count(got, "<dc:identifier"); n != 3 {
		t.Errorf("identifier count %d, want 3 (parse-time dedup must not delete an element):\n%s", n, got)
	}
	if !strings.Contains(got, `opf:scheme="calibre"`) {
		t.Errorf("calibre scheme lost:\n%s", got)
	}
}

func TestSetPrimaryTagListUnchangedListIsANoOp(t *testing.T) {
	const opf = `<metadata><dc:creator opf:role="aut" opf:file-as="Niven, Larry">Larry Niven</dc:creator>
<dc:creator opf:role="aut" opf:file-as="Barnes, Steven">Steven Barnes</dc:creator></metadata>`
	out, changed := setPrimaryTagList([]byte(opf), "creator",
		[]string{"Larry Niven", "Steven Barnes"}, false)
	if changed {
		t.Error("writing the same list back reported a change")
	}
	if string(out) != opf {
		t.Errorf("buffer was rewritten for no reason:\ngot:  %s\nwant: %s", out, opf)
	}
}

// setSingleTag used to delete the element and append a bare one at the end of
// the metadata block. That lost the id EPUB3 <meta refines="#id"> points at and
// reordered the element, and it did so even when the value was unchanged --
// 142 books in a real library ended up with dangling refines because every
// apply rewrote dc:title it had no reason to touch.
func TestSetSingleTagKeepsAttributesAndPosition(t *testing.T) {
	const opf = `<metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
<dc:title id="maintitle">Dinosaur Planet Survivors</dc:title>
<meta refines="#maintitle" property="title-type">main</meta>
<dc:creator>Anne McCaffrey</dc:creator>
</metadata>`

	// Same value back again: must be a no-op.
	out, changed := setSingleTag([]byte(opf), "title", "Dinosaur Planet Survivors", false, false)
	if changed {
		t.Error("rewriting an unchanged title reported a change")
	}
	if string(out) != opf {
		t.Errorf("unchanged title rewrote the buffer:\ngot:  %s\nwant: %s", out, opf)
	}

	// A genuine change keeps the id and the element's position.
	out2, changed2 := setSingleTag([]byte(opf), "title", "Dinosaur Planet", false, false)
	if !changed2 {
		t.Error("a real change reported no change")
	}
	got := string(out2)
	if !strings.Contains(got, `<dc:title id="maintitle">Dinosaur Planet</dc:title>`) {
		t.Errorf("title lost its id attribute:\n%s", got)
	}
	refs := regexp.MustCompile(`refines="#([^"]+)"`).FindAllStringSubmatch(got, -1)
	for _, r := range refs {
		if !regexp.MustCompile(`\bid="` + regexp.QuoteMeta(r[1]) + `"`).MatchString(got) {
			t.Errorf("refines=%q dangles after the rewrite:\n%s", r[1], got)
		}
	}
	if strings.Index(got, "<dc:title") > strings.Index(got, "<dc:creator") {
		t.Errorf("title was moved after creator:\n%s", got)
	}
}

// A setter that returns its input unchanged must not let a later setter's
// append reach through into the enclosing OPF buffer. When it did, the first
// no-op setter left metadataInner aliasing the parent, and appending subjects
// overwrote </metadata>, truncating the file.
func TestRewriteOPFMetadataDoesNotTruncateWhenATagIsUnchanged(t *testing.T) {
	const opf = `<package version="2.0"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/">` +
		`<dc:title>Dream Park</dc:title>` +
		`<dc:creator opf:role="aut">Larry Niven</dc:creator><dc:creator>Steven Barnes</dc:creator>` +
		`<dc:identifier id="ISBN">0441166601</dc:identifier><dc:identifier>uuid-xyz</dc:identifier>` +
		`</metadata></package>`

	out, err := rewriteOPFMetadata([]byte(opf), MetadataUpdate{
		Title:       "Dream Park", // unchanged: the no-op path
		Creators:    []string{"Larry Niven", "Steven Barnes"},
		Identifiers: []string{"0441166601", "uuid-xyz"},
		Subjects:    []string{"Science Fiction"},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	if !strings.Contains(got, "</metadata>") {
		t.Fatalf("OPF was truncated -- </metadata> lost:\n%s", got)
	}
	if !strings.Contains(got, "</package>") {
		t.Fatalf("OPF was truncated -- </package> lost:\n%s", got)
	}
	if n := strings.Count(got, "<dc:subject"); n != 1 {
		t.Errorf("subject written %d times, want 1:\n%s", n, got)
	}
	if !strings.Contains(got, `<dc:title>Dream Park</dc:title>`) {
		t.Errorf("unchanged title was disturbed:\n%s", got)
	}
}

// EPUB3 carries a subtitle as a second dc:title that <meta refines> points at.
// Treating dc:title as strictly single-valued deleted it and dangled the
// reference -- 8 books in a real library lost their subtitle that way.
func TestSetSingleTagKeepsEPUB3Subtitle(t *testing.T) {
	const opf = `<metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
<dc:title id="maintitle">The Golden Enclaves</dc:title>
<dc:title id="subtitle">Scholomance Book Three</dc:title>
<meta refines="#maintitle" property="title-type">main</meta>
<meta refines="#subtitle" property="title-type">subtitle</meta>
</metadata>`

	out, _ := setSingleTag([]byte(opf), "title", "The Golden Enclaves Revised", false, false)
	got := string(out)
	if n := strings.Count(got, "<dc:title"); n != 2 {
		t.Errorf("title count %d, want 2 (subtitle must survive):\n%s", n, got)
	}
	if !strings.Contains(got, `<dc:title id="subtitle">Scholomance Book Three</dc:title>`) {
		t.Errorf("subtitle was destroyed:\n%s", got)
	}
	for _, r := range regexp.MustCompile(`refines="#([^"]+)"`).FindAllStringSubmatch(got, -1) {
		if !regexp.MustCompile(`\bid="` + regexp.QuoteMeta(r[1]) + `"`).MatchString(got) {
			t.Errorf("refines=%q dangles:\n%s", r[1], got)
		}
	}
}

// buildEPUBWithOPF writes a minimal EPUB whose package document is `opf`.
func buildEPUBWithOPF(t *testing.T, dir, name, opf string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	// mimetype must come first, as OCF requires -- a map here made the order
	// random, and the invariance check rightly refused the result.
	for _, e := range []struct{ name, body string }{
		{"mimetype", "application/epub+zip"},
		{"META-INF/container.xml", `<container><rootfiles><rootfile full-path="content.opf"/></rootfiles></container>`},
		{"content.opf", opf},
	} {
		w, err := zw.Create(e.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

const richOPF = `<package version="3.0" unique-identifier="uuid_id"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:opf="http://www.idpf.org/2007/opf">
<dc:title id="maintitle">Wherever You Are</dc:title>
<dc:title id="subtitle">Book Two</dc:title>
<meta refines="#maintitle" property="title-type">main</meta>
<meta refines="#subtitle" property="title-type">subtitle</meta>
<dc:creator opf:role="aut" opf:file-as="Niven, Larry">Larry Niven</dc:creator>
<dc:creator opf:role="aut">Steven Barnes</dc:creator>
<dc:identifier opf:scheme="ISBN">9781950165766</dc:identifier>
<dc:identifier id="uuid_id" opf:scheme="uuid">88b2c5f6-7dc5-4bc5-830a-15877c250ccc</dc:identifier>
</metadata><manifest/></package>`

// Each case is a way the writer has actually damaged a book. The guard must
// refuse the swap and leave the original in place.
func TestAssertNoRewriteRegressionRefusesRealDamage(t *testing.T) {
	cases := []struct {
		name    string
		damaged string
		want    string
	}{
		{
			name: "opf:scheme stripped from identifiers",
			damaged: strings.ReplaceAll(richOPF,
				`<dc:identifier opf:scheme="ISBN">9781950165766</dc:identifier>`,
				`<dc:identifier>9781950165766</dc:identifier>`),
			want: "carrying attributes dropped",
		},
		{
			name: "unique-identifier target lost its id",
			damaged: strings.ReplaceAll(richOPF,
				`<dc:identifier id="uuid_id" opf:scheme="uuid">`,
				`<dc:identifier opf:scheme="uuid">`),
			want: "no longer resolves",
		},
		{
			name: "EPUB3 subtitle deleted, dangling the refines",
			damaged: strings.ReplaceAll(richOPF,
				`<dc:title id="subtitle">Book Two</dc:title>`, ``),
			want: "refines no longer resolve",
		},
		{
			name: "co-author dropped",
			damaged: strings.ReplaceAll(richOPF,
				`<dc:creator opf:role="aut">Steven Barnes</dc:creator>`, ``),
			want: "dc:creator count dropped",
		},
		{
			name:    "OPF truncated past </metadata>",
			damaged: richOPF[:strings.Index(richOPF, "</metadata>")],
			want:    "truncated",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			orig := buildEPUBWithOPF(t, dir, "orig.epub", richOPF)
			bad := buildEPUBWithOPF(t, dir, "bad.epub", c.damaged)
			err := assertNoRewriteRegression(orig, bad, OPFOnly("content.opf", nil, "test"))
			if err == nil {
				t.Fatalf("guard allowed the write; expected it to refuse (%s)", c.want)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("error does not explain the damage.\ngot:  %v\nwant substring: %q", err, c.want)
			}
		})
	}
}

// It must not block legitimate edits, or it is worse than useless.
// A rewrite that leaves the package unparseable is refused, whatever else it
// kept.
func TestAssertNoRewriteRegressionRefusesMalformedXML(t *testing.T) {
	dir := t.TempDir()
	good := `<?xml version="1.0"?><package xmlns="http://www.idpf.org/2007/opf" version="2.0" unique-identifier="u"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>T</dc:title><dc:identifier id="u">x</dc:identifier></metadata><manifest><item id="a" href="a.jpg" media-type="image/jpeg"></item></manifest><spine/></package>`
	bad := strings.Replace(good, `<item id="a" href="a.jpg" media-type="image/jpeg">`, "", 1)
	before := buildEPUBWithOPF(t, dir, "before.epub", good)
	after := buildEPUBWithOPF(t, dir, "after.epub", bad)
	if err := assertNoRewriteRegression(before, after, OPFOnly("content.opf", nil, "test")); err == nil || !strings.Contains(err.Error(), "well-formed") {
		t.Fatalf("err = %v, want a well-formedness refusal", err)
	}
	// An original that was already malformed is no baseline to hold to.
	if err := assertNoRewriteRegression(after, after, OPFOnly("content.opf", nil, "test")); err != nil {
		t.Errorf("pre-existing malformation refused: %v", err)
	}
}

func TestAssertNoRewriteRegressionAllowsGoodWrites(t *testing.T) {
	cases := []struct{ name, after string }{
		{"identical", richOPF},
		{"subject added", strings.Replace(richOPF, "</metadata>",
			"<dc:subject>Science Fiction</dc:subject></metadata>", 1)},
		{"title text changed, id kept", strings.Replace(richOPF,
			`<dc:title id="maintitle">Wherever You Are</dc:title>`,
			`<dc:title id="maintitle">Wherever You Are, Revised</dc:title>`, 1)},
		{"identifier added", strings.Replace(richOPF, "</metadata>",
			`<dc:identifier opf:scheme="ASIN">B07YK8GNDT</dc:identifier></metadata>`, 1)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			orig := buildEPUBWithOPF(t, dir, "orig.epub", richOPF)
			good := buildEPUBWithOPF(t, dir, "good.epub", c.after)
			if err := assertNoRewriteRegression(orig, good, OPFOnly("content.opf", nil, "test")); err != nil {
				t.Errorf("guard blocked a legitimate write: %v", err)
			}
		})
	}
}

// A book that arrives already broken must still be editable: the contract is
// "no worse than before", not "valid".
func TestAssertNoRewriteRegressionToleratesPreExistingDamage(t *testing.T) {
	const alreadyBroken = `<package version="3.0" unique-identifier="bookid"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
<dc:title>Past Tense</dc:title>
<meta refines="#nothing" property="title-type">main</meta>
<dc:identifier id="other">urn:uuid:abc</dc:identifier>
</metadata><manifest/></package>`
	dir := t.TempDir()
	orig := buildEPUBWithOPF(t, dir, "orig.epub", alreadyBroken)
	// same pre-existing faults, plus a legitimately added subject
	after := strings.Replace(alreadyBroken, "</metadata>",
		"<dc:subject>Thriller</dc:subject></metadata>", 1)
	good := buildEPUBWithOPF(t, dir, "good.epub", after)
	if err := assertNoRewriteRegression(orig, good, OPFOnly("content.opf", nil, "test")); err != nil {
		t.Errorf("guard refused an edit to an already-broken book: %v", err)
	}
}

// If the rewrite produced something unreadable, the original must survive.
func TestAssertNoRewriteRegressionRefusesUnreadableRewrite(t *testing.T) {
	dir := t.TempDir()
	orig := buildEPUBWithOPF(t, dir, "orig.epub", richOPF)
	junk := filepath.Join(dir, "junk.epub")
	if err := os.WriteFile(junk, []byte("not a zip at all"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := assertNoRewriteRegression(orig, junk, OPFOnly("content.opf", nil, "test")); err == nil {
		t.Error("guard allowed an unreadable rewrite to replace a good file")
	}
}

// The invariant the guard exists to enforce: a metadata write either lands
// cleanly or leaves the original file exactly as it was. It must never leave a
// degraded file behind. Run this against a buggy writer and it fails unless the
// guard refuses the swap.
func TestUpdateEPUBMetadataNeverLeavesADegradedFile(t *testing.T) {
	dir := t.TempDir()
	path := buildEPUBWithOPF(t, dir, "book.epub", richOPF)
	before := summariseOPF([]byte(richOPF))

	_, err := UpdateEPUBMetadata(path, MetadataUpdate{
		Title:       "Wherever You Are",
		Creators:    []string{"Larry Niven", "Steven Barnes"},
		Identifiers: []string{"9781950165766", "88b2c5f6-7dc5-4bc5-830a-15877c250ccc"},
		Subjects:    []string{"Science Fiction"},
	})

	doc, rerr := readOPFFromEPUB(path)
	if rerr != nil {
		t.Fatalf("file is unreadable after the write attempt: %v", rerr)
	}
	after := summariseOPF(doc)

	if reg := after.regressionAgainst(before, nil); reg != nil {
		t.Fatalf("file on disk was degraded (write err=%v): %v", err, reg)
	}
	if err != nil {
		// Refused is an acceptable outcome; silent damage is not.
		t.Logf("write was refused, original intact: %v", err)
	}
}

// writeRealisticEPUB builds an EPUB the way real ones arrive: mimetype first,
// stored, with an MS-DOS timestamp and no extra field. Reading such an entry
// back yields a non-zero Modified, which is what used to make a rewrite
// append an extended-timestamp extra field to it.
func writeRealisticEPUB(t *testing.T, path string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	add := func(name string, method uint16, body string) {
		h := &zip.FileHeader{Name: name, Method: method}
		h.ModifiedDate, h.ModifiedTime = 0x5a21, 0x6000 //nolint:staticcheck // DOS fields on purpose: no extra field
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(body))
	}
	add("mimetype", zip.Store, "application/epub+zip")
	add("META-INF/container.xml", zip.Deflate, `<?xml version="1.0"?><container xmlns="urn:oasis:names:tc:opendocument:xmlns:container" version="1.0"><rootfiles><rootfile full-path="content.opf" media-type="application/oebps-package+xml"/></rootfiles></container>`)
	add("content.opf", zip.Deflate, `<?xml version="1.0"?>
<package xmlns="http://www.idpf.org/2007/opf" version="2.0" unique-identifier="u">
<metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>T</dc:title><dc:creator>A</dc:creator><dc:identifier id="u">x</dc:identifier></metadata>
<manifest><item id="t" href="t.xhtml" media-type="application/xhtml+xml"/></manifest>
<spine><itemref idref="t"/></spine>
</package>`)
	add("t.xhtml", zip.Deflate, strings.Repeat("<p>text</p>", 200))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
}

type rawEntry struct {
	extra  string
	method uint16
	data   string
}

func rawEntries(t *testing.T, path string) (first string, out map[string]rawEntry) {
	t.Helper()
	r, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	out = map[string]rawEntry{}
	for i, f := range r.File {
		if i == 0 {
			first = f.Name
		}
		rc, err := f.OpenRaw()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		out[f.Name] = rawEntry{extra: string(f.Extra), method: f.Method, data: string(b)}
	}
	return first, out
}

// The EPUB container rules forbid an extra field on mimetype (epubcheck
// PKG-005), and every entry a write does not mean to change should come out
// byte-identical -- not decompressed and recompressed.
func TestRewritesCopyUntouchedEntriesVerbatim(t *testing.T) {
	for name, write := range map[string]func(string) error{
		"metadata": func(p string) error {
			_, err := UpdateEPUBMetadata(p, MetadataUpdate{Title: "T", Creator: "A", Identifier: "x", Description: "added"})
			return err
		},
		"cover": func(p string) error {
			var buf bytes.Buffer
			_ = jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 60, 90)), nil)
			return WriteCoverBytesToEPUB(p, buf.Bytes())
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "b.epub")
			writeRealisticEPUB(t, path)
			_, before := rawEntries(t, path)
			if err := write(path); err != nil {
				t.Fatal(err)
			}
			first, after := rawEntries(t, path)

			if first != "mimetype" {
				t.Errorf("first entry is %q, want mimetype", first)
			}
			m := after["mimetype"]
			if m.extra != "" {
				t.Errorf("mimetype gained an extra field (%x): epubcheck PKG-005", m.extra)
			}
			if m.method != zip.Store {
				t.Errorf("mimetype method %d, want stored", m.method)
			}
			for _, n := range []string{"mimetype", "META-INF/container.xml", "t.xhtml"} {
				if after[n] != before[n] {
					t.Errorf("%s was not copied verbatim", n)
				}
			}
			// Re-created entries keep their own header too: no timestamp
			// extra field appears that the original did not have.
			for n, e := range after {
				if b, ok := before[n]; ok && e.extra != b.extra {
					t.Errorf("%s header gained an extra field (%x)", n, e.extra)
				}
			}
		})
	}
}

// Some EPUBs store directory entries deflated, with a two-byte empty body.
// Copying those raw is refused by the zip writer; a rewrite must still work.
func TestRewriteSurvivesDeflatedDirectoryEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d.epub")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, _ := zw.CreateHeader(&zip.FileHeader{Name: "mimetype", Method: zip.Store})
	_, _ = w.Write([]byte("application/epub+zip"))
	// CreateRaw lets the test write the deflated empty body real files carry.
	for _, dir := range []string{"META-INF/", "text/"} {
		dw, err := zw.CreateRaw(&zip.FileHeader{Name: dir, Method: zip.Deflate, CompressedSize64: 2, CRC32: 0})
		if err != nil {
			t.Fatal(err)
		}
		_ = dw // the writer refuses data for a directory; the header is what matters
	}
	for name, body := range map[string]string{
		"META-INF/container.xml": `<?xml version="1.0"?><container xmlns="urn:oasis:names:tc:opendocument:xmlns:container" version="1.0"><rootfiles><rootfile full-path="content.opf" media-type="application/oebps-package+xml"/></rootfiles></container>`,
		"content.opf":            `<?xml version="1.0"?><package xmlns="http://www.idpf.org/2007/opf" version="2.0" unique-identifier="u"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>T</dc:title><dc:creator>A</dc:creator><dc:identifier id="u">x</dc:identifier></metadata><manifest><item id="t" href="text/t.xhtml" media-type="application/xhtml+xml"/></manifest><spine><itemref idref="t"/></spine></package>`,
		"text/t.xhtml":           `<html><body/></html>`,
	} {
		ew, _ := zw.Create(name)
		_, _ = ew.Write([]byte(body))
	}
	_ = zw.Close()
	_ = f.Close()

	if _, err := UpdateEPUBMetadata(path, MetadataUpdate{Title: "T", Creator: "A", Identifier: "x", Description: "d"}); err != nil {
		t.Fatalf("rewrite failed: %v", err)
	}
	r, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	dirs := 0
	for _, e := range r.File {
		if strings.HasSuffix(e.Name, "/") {
			dirs++
		}
	}
	if dirs != 2 {
		t.Errorf("%d directory entries after rewrite, want 2", dirs)
	}
}

// Each case below is damage found on a real 3,825-book library AFTER the guard
// shipped, because the guard only looked at title, creator and identifier.
// Field names are the point of these tests: a guard scoped to the fields a bug
// was already found in cannot catch the next one.
func TestGuardCoversEveryFieldAWriteCanTouch(t *testing.T) {
	const rich = `<package version="3.0" unique-identifier="uuid_id"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:opf="http://www.idpf.org/2007/opf">
<dc:title>Ride Proud, Rebel!</dc:title>
<dc:creator opf:role="aut">Andre Norton</dc:creator>
<dc:identifier id="uuid_id" opf:scheme="uuid">abc-123</dc:identifier>
<dc:language>ar-SA</dc:language>
<dc:language>en-US</dc:language>
<dc:date opf:event="publication">2014-01-30</dc:date>
<dc:date opf:event="modification">2020-01-01</dc:date>
<dc:description>A superb Gothic SF novel.</dc:description>
<dc:description>Until disaster strikes.</dc:description>
<dc:publisher>Open Road</dc:publisher>
<dc:subject>Fiction</dc:subject>
<dc:subject>Westerns</dc:subject>
<dc:contributor opf:role="edt">An Editor</dc:contributor>
<dc:rights>All rights reserved</dc:rights>
</metadata><manifest/></package>`

	cases := []struct{ name, remove, want string }{
		{"language deleted (left the book tagged ar-SA)", `<dc:language>en-US</dc:language>`, "dc:language"},
		{"publication date deleted", `<dc:date opf:event="publication">2014-01-30</dc:date>`, "dc:date"},
		{"description paragraph deleted", `<dc:description>Until disaster strikes.</dc:description>`, "dc:description"},
		{"subject deleted", `<dc:subject>Westerns</dc:subject>`, "dc:subject"},
		{"contributor deleted", `<dc:contributor opf:role="edt">An Editor</dc:contributor>`, "dc:contributor"},
		{"publisher deleted", `<dc:publisher>Open Road</dc:publisher>`, "dc:publisher"},
		{"rights deleted", `<dc:rights>All rights reserved</dc:rights>`, "dc:rights"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			orig := buildEPUBWithOPF(t, dir, "orig.epub", rich)
			bad := buildEPUBWithOPF(t, dir, "bad.epub", strings.Replace(rich, c.remove, "", 1))
			err := assertNoRewriteRegression(orig, bad, OPFOnly("content.opf", nil, "test"))
			if err == nil {
				t.Fatalf("guard allowed %s to be deleted", c.want)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("error should name the field.\ngot:  %v\nwant substring: %q", err, c.want)
			}
		})
	}
}

// The subtler shape: element count holds, but one element is overwritten with
// another's text, so a value vanishes while the count looks healthy.
func TestGuardCatchesAValueLostWithoutACountChange(t *testing.T) {
	const before = `<metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
<dc:description>Paragraph one.</dc:description>
<dc:description>Paragraph two.</dc:description>
</metadata>`
	after := `<metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
<dc:description>Paragraph one.</dc:description>
<dc:description>Paragraph one.</dc:description>
</metadata>`
	dir := t.TempDir()
	o := buildEPUBWithOPF(t, dir, "o.epub", before)
	b := buildEPUBWithOPF(t, dir, "b.epub", after)
	err := assertNoRewriteRegression(o, b, OPFOnly("content.opf", nil, "test"))
	if err == nil {
		t.Fatal("guard allowed a value to vanish while the count stayed the same")
	}
	if !strings.Contains(err.Error(), "Paragraph two") {
		t.Errorf("error should name the lost value, got: %v", err)
	}
}

// And it must still permit the writes the product exists to make.
func TestGuardStillAllowsIntendedWrites(t *testing.T) {
	const before = `<metadata xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:opf="http://www.idpf.org/2007/opf">
<dc:title>ringworld</dc:title>
<dc:creator opf:role="aut">Niven, Larry</dc:creator>
<dc:description>Old blurb.</dc:description>
</metadata>`
	for _, c := range []struct{ name, after string }{
		{"title normalized", strings.Replace(before, "<dc:title>ringworld</dc:title>", "<dc:title>Ringworld</dc:title>", 1)},
		{"author canonicalized", strings.Replace(before, `opf:role="aut">Niven, Larry<`, `opf:role="aut">Larry Niven<`, 1)},
		{"description enriched", strings.Replace(before, "Old blurb.", "A much better blurb from upstream.", 1)},
		{"subjects added", strings.Replace(before, "</metadata>", "<dc:subject>SF</dc:subject></metadata>", 1)},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			o := buildEPUBWithOPF(t, dir, "o.epub", before)
			a := buildEPUBWithOPF(t, dir, "a.epub", c.after)
			if err := assertNoRewriteRegression(o, a, OPFOnly("content.opf", nil, "test")); err != nil {
				t.Errorf("guard blocked an intended write: %v", err)
			}
		})
	}
}
