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
