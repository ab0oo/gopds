// SPDX-License-Identifier: MIT

package scanner

import (
	"archive/zip"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// goTS is one extended-timestamp extra field as Go's zip writer adds it.
var goTS = []byte{0x55, 0x54, 0x05, 0x00, 0x01, 0x10, 0x20, 0x30, 0x40}

// buildRawEPUB writes an EPUB whose mimetype entry carries the given extra
// field and method, with an OEBPS/content.opf and the given other files.
func buildRawEPUB(t *testing.T, mimeExtra []byte, mimeMethod uint16, opf string, files map[string]string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "b.epub")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.CreateHeader(&zip.FileHeader{Name: "mimetype", Method: mimeMethod, Extra: mimeExtra})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("application/epub+zip"))
	all := map[string]string{
		"META-INF/container.xml": `<?xml version="1.0"?><container xmlns="urn:oasis:names:tc:opendocument:xmlns:container" version="1.0"><rootfiles><rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/></rootfiles></container>`,
		"OEBPS/content.opf":      opf,
	}
	for k, v := range files {
		all[k] = v
	}
	names := make([]string, 0, len(all))
	for k := range all {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, name := range names {
		w, _ := zw.Create(name)
		_, _ = w.Write([]byte(all[name]))
	}
	_ = zw.Close()
	_ = f.Close()
	return p
}

// damagedEPUB2 is what the old cover writer left behind in a calibre-style
// EPUB 2 book: its own cover-image item with an EPUB 3 attribute, the old
// <meta name="cover"> target deleted but still declared, a title page and a
// second page pointing at deleted images, and one unrelated broken image the
// old writer did not cause.
func damagedEPUB2(t *testing.T, mimeExtra []byte) string {
	t.Helper()
	opf := `<?xml version="1.0"?><package xmlns="http://www.idpf.org/2007/opf" version="2.0" unique-identifier="u">
<metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>T</dc:title><dc:creator>A</dc:creator><dc:identifier id="u">x</dc:identifier>
<meta name="cover" content="cover-image"/></metadata>
<manifest>
<item id="title" href="Text/titlepage.xhtml" media-type="application/xhtml+xml"/>
<item id="c1" href="Text/c1.xhtml" media-type="application/xhtml+xml"/>
<item id="ad" href="Text/ad.xhtml" media-type="application/xhtml+xml"/>
<item id="img6" href="Images/00006.jpeg" media-type="image/jpeg"/>
<item id="fig" href="Images/fig&amp;1.png" media-type="image/png"/>
<item id="cover-image" href="cover.jpg" media-type="image/jpeg" properties="cover-image"/></manifest>
<spine><itemref idref="title"/><itemref idref="c1"/><itemref idref="ad"/></spine></package>`
	return buildRawEPUB(t, mimeExtra, zip.Store, opf, map[string]string{
		"OEBPS/cover.jpg":            "JPEG",
		"OEBPS/Images/fig&1.png":     "PNG",
		"OEBPS/Text/titlepage.xhtml": `<html><body><svg><image xlink:href="../Images/00006.jpeg"/></svg></body></html>`,
		"OEBPS/Text/c1.xhtml":        `<html><body><p>Text</p><img src="../Images/cover.jpeg"/><img src="../Images/fig&amp;1.png"/></body></html>`,
		"OEBPS/Text/ad.xhtml":        `<html><body><img src='../Images/other ad.png'/></body></html>`,
	})
}

func TestRepairEPUBUndoesOldCoverWriterDamage(t *testing.T) {
	p := damagedEPUB2(t, nil)
	before := entry(t, p, "OEBPS/Text/ad.xhtml")

	got, err := RepairEPUB(p)
	if err != nil {
		t.Fatal(err)
	}
	if got.Mimetype {
		t.Error("a clean mimetype entry was marked for repair")
	}
	if !got.EPUB2Properties {
		t.Error("EPUB 2 properties attribute not removed")
	}
	if len(got.DroppedItems) != 1 || got.DroppedItems[0] != "Images/00006.jpeg" {
		t.Errorf("dropped items = %v", got.DroppedItems)
	}
	if len(got.CoverRefs) != 2 {
		t.Errorf("cover refs = %+v", got.CoverRefs)
	}
	if len(got.Unrepaired) != 1 || !strings.Contains(got.Unrepaired[0], "other ad.png") {
		t.Errorf("unrepaired = %v", got.Unrepaired)
	}

	opf := string(entry(t, p, "OEBPS/content.opf"))
	if strings.Contains(opf, "properties=") || strings.Contains(opf, "00006.jpeg") {
		t.Errorf("OPF not repaired:\n%s", opf)
	}
	if !strings.Contains(opf, `<item id="cover-image" href="cover.jpg" media-type="image/jpeg"/>`) ||
		!strings.Contains(opf, `href="Images/fig&amp;1.png"`) {
		t.Errorf("OPF lost something it should keep:\n%s", opf)
	}
	if s := string(entry(t, p, "OEBPS/Text/titlepage.xhtml")); !strings.Contains(s, `xlink:href="../cover.jpg"`) {
		t.Errorf("title page not repointed: %s", s)
	}
	c1 := string(entry(t, p, "OEBPS/Text/c1.xhtml"))
	if !strings.Contains(c1, `src="../cover.jpg"`) || !strings.Contains(c1, `src="../Images/fig&amp;1.png"`) {
		t.Errorf("c1 wrong: %s", c1)
	}
	if !bytes.Equal(entry(t, p, "OEBPS/Text/ad.xhtml"), before) {
		t.Error("a broken reference the old writer did not cause was changed")
	}

	again, err := PlanEPUBRepair(p)
	if err != nil {
		t.Fatal(err)
	}
	if again.Needed() {
		t.Errorf("second pass still wants to repair: %+v", again)
	}
}

func TestRepairEPUBCleansStackedTimestampMimetype(t *testing.T) {
	for _, tc := range []struct {
		name   string
		extra  []byte
		method uint16
	}{
		{"one", goTS, zip.Store},
		{"stacked", append(append([]byte{}, goTS...), goTS...), zip.Store},
		{"deflated", goTS, zip.Deflate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opf := `<?xml version="1.0"?><package xmlns="http://www.idpf.org/2007/opf" version="3.0"><metadata/><manifest/><spine/></package>`
			p := buildRawEPUB(t, tc.extra, tc.method, opf, map[string]string{"OEBPS/a.xhtml": "<html/>"})
			_, beforeRaw := rawEntries(t, p)

			got, err := RepairEPUB(p)
			if err != nil {
				t.Fatal(err)
			}
			if !got.Mimetype {
				t.Fatal("mimetype not repaired")
			}
			first, after := rawEntries(t, p)
			if first != "mimetype" {
				t.Fatalf("first entry is %q", first)
			}
			r, _ := zip.OpenReader(p)
			m := r.File[0]
			if len(m.Extra) != 0 || m.Method != zip.Store || m.Flags&0x8 != 0 {
				t.Errorf("mimetype header still wrong: extra=%x method=%d flags=%x", m.Extra, m.Method, m.Flags)
			}
			r.Close()
			if string(entry(t, p, "mimetype")) != "application/epub+zip" {
				t.Error("mimetype body changed")
			}
			for n, e := range beforeRaw {
				if n != "mimetype" && after[n] != e {
					t.Errorf("%s was not copied verbatim", n)
				}
			}
			if again, _ := PlanEPUBRepair(p); again.Needed() {
				t.Errorf("second pass still wants to repair: %+v", again)
			}
		})
	}
}

// Extra fields another tool wrote, and broken images in a book gopds never
// wrote a cover into, are not gopds's damage and are left alone.
func TestRepairEPUBLeavesOtherToolsAlone(t *testing.T) {
	foreign := []byte{0x75, 0x70, 0x05, 0x00, 0x01, 0, 0, 0, 0}
	opf := `<?xml version="1.0"?><package xmlns="http://www.idpf.org/2007/opf" version="2.0"><metadata><meta name="cover" content="c"/></metadata>
<manifest><item id="t" href="t.xhtml" media-type="application/xhtml+xml"/><item id="c" href="cover.jpg" media-type="image/jpeg" properties="cover-image"/></manifest><spine><itemref idref="t"/></spine></package>`
	p := buildRawEPUB(t, foreign, zip.Store, opf, map[string]string{"OEBPS/t.xhtml": `<img src="gone.jpg"/>`})
	before, _ := os.ReadFile(p)
	got, err := RepairEPUB(p)
	if err != nil {
		t.Fatal(err)
	}
	if got.Needed() || len(got.Unrepaired) != 0 {
		t.Errorf("repair touched a book gopds did not damage: %+v", got)
	}
	after, _ := os.ReadFile(p)
	if !bytes.Equal(before, after) {
		t.Error("file was rewritten")
	}
}

// A book that happens to have a cover-image item on cover.jpg, but whose
// <meta name="cover"> names something else, was not written by the old cover
// writer: its broken images are not repointed.
func TestRepairEPUBNeedsTheWholeFingerprint(t *testing.T) {
	opf := `<?xml version="1.0"?><package xmlns="http://www.idpf.org/2007/opf" version="3.0"><metadata><meta name="cover" content="other"/></metadata>
<manifest><item id="t" href="t.xhtml" media-type="application/xhtml+xml"/><item id="cover-image" href="cover.jpg" media-type="image/jpeg"/><item id="other" href="o.jpg" media-type="image/jpeg"/></manifest><spine><itemref idref="t"/></spine></package>`
	p := buildRawEPUB(t, nil, zip.Store, opf, map[string]string{"OEBPS/t.xhtml": `<img src="gone.jpg"/>`, "OEBPS/cover.jpg": "J", "OEBPS/o.jpg": "J"})
	before, _ := os.ReadFile(p)
	if got, err := RepairEPUB(p); err != nil || got.Needed() {
		t.Errorf("repaired a book without the old writer's fingerprint: %+v %v", got, err)
	}
	after, _ := os.ReadFile(p)
	if !bytes.Equal(before, after) {
		t.Error("file was rewritten")
	}
}

// The web UI's cover write now overwrites the declared image in place, so a
// title page pointing at it keeps working and the EPUB 2 package gains no
// properties attribute.
func TestWriteCoverBytesToEPUBReplacesInPlace(t *testing.T) {
	opf := `<?xml version="1.0"?><package xmlns="http://www.idpf.org/2007/opf" version="2.0" unique-identifier="u"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>T</dc:title><dc:identifier id="u">x</dc:identifier><meta name="cover" content="cv"/></metadata>
<manifest><item id="t" href="titlepage.xhtml" media-type="application/xhtml+xml"/><item id="cv" href="cover.jpeg" media-type="image/jpeg"/></manifest><spine><itemref idref="t"/></spine></package>`
	p := buildRawEPUB(t, nil, zip.Store, opf, map[string]string{
		"OEBPS/titlepage.xhtml": `<img src="cover.jpeg"/>`,
		"OEBPS/cover.jpeg":      string(encoded(t, 10, 15, false)),
	})
	if err := WriteCoverBytesToEPUB(p, encoded(t, 40, 60, true)); err != nil {
		t.Fatal(err)
	}
	if string(entry(t, p, "OEBPS/content.opf")) != opf {
		t.Error("OPF changed")
	}
	if entry(t, p, "OEBPS/cover.jpg") != nil {
		t.Error("a new cover.jpg was created")
	}
	if b := entry(t, p, "OEBPS/cover.jpeg"); len(b) == 0 || bytes.Equal(b, encoded(t, 10, 15, false)) {
		t.Error("declared cover not replaced")
	}
	if got, _ := PlanEPUBRepair(p); got.Needed() {
		t.Errorf("a fresh cover write left damage: %+v", got)
	}
}

// A book with no cover gets one by insertion only.
func TestWriteCoverBytesToEPUBAddsACoverWhenNoneIsDeclared(t *testing.T) {
	for _, version := range []string{"2.0", "3.0"} {
		t.Run(version, func(t *testing.T) {
			opf := `<?xml version="1.0"?><package xmlns="http://www.idpf.org/2007/opf" version="` + version + `" unique-identifier="u"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>T</dc:title><dc:identifier id="u">x</dc:identifier></metadata>
<manifest><item id="t" href="t.xhtml" media-type="application/xhtml+xml"/></manifest><spine><itemref idref="t"/></spine></package>`
			p := buildRawEPUB(t, nil, zip.Store, opf, map[string]string{"OEBPS/t.xhtml": "<html/>"})
			_, beforeRaw := rawEntries(t, p)
			if err := WriteCoverBytesToEPUB(p, encoded(t, 40, 60, true)); err != nil {
				t.Fatal(err)
			}
			got := string(entry(t, p, "OEBPS/content.opf"))
			wantItem := `<item id="gopds-cover" href="gopds-cover.jpg" media-type="image/jpeg"/>`
			if version == "3.0" {
				wantItem = `<item id="gopds-cover" href="gopds-cover.jpg" media-type="image/jpeg" properties="cover-image"/>`
			}
			if !strings.Contains(got, wantItem) || !strings.Contains(got, `<meta name="cover" content="gopds-cover"/>`) {
				t.Errorf("cover not declared:\n%s", got)
			}
			stripped := strings.Replace(strings.Replace(got, wantItem+"\n", "", 1), `<meta name="cover" content="gopds-cover"/>`+"\n", "", 1)
			if stripped != opf {
				t.Errorf("OPF changed beyond the insertions:\n%s", got)
			}
			if len(entry(t, p, "OEBPS/gopds-cover.jpg")) == 0 {
				t.Error("cover image not added")
			}
			_, after := rawEntries(t, p)
			for n, e := range beforeRaw {
				if n != "OEBPS/content.opf" && after[n] != e {
					t.Errorf("%s was not copied verbatim", n)
				}
			}
		})
	}
}

// A declared cover that cannot be re-encoded in kind is refused, not
// replaced by a second declaration or a reshaped package.
func TestWriteCoverBytesToEPUBRefusesAnUnreplaceableDeclaredCover(t *testing.T) {
	opf := `<?xml version="1.0"?><package xmlns="http://www.idpf.org/2007/opf" version="2.0"><metadata><meta name="cover" content="g"/></metadata>
<manifest><item id="t" href="t.xhtml" media-type="application/xhtml+xml"/><item id="g" href="cover.gif" media-type="image/gif"/></manifest><spine><itemref idref="t"/></spine></package>`
	p := buildRawEPUB(t, nil, zip.Store, opf, map[string]string{"OEBPS/t.xhtml": `<img src="cover.gif"/>`, "OEBPS/cover.gif": "GIF89a"})
	before, _ := os.ReadFile(p)
	err := WriteCoverBytesToEPUB(p, encoded(t, 40, 60, false))
	if !errors.Is(err, ErrNoReplaceableCover) {
		t.Fatalf("err = %v", err)
	}
	after, _ := os.ReadFile(p)
	if !bytes.Equal(before, after) {
		t.Error("file changed")
	}
}

func TestRelativeZipPath(t *testing.T) {
	for _, tc := range [][3]string{
		{"OEBPS/Text", "OEBPS/cover.jpg", "../cover.jpg"},
		{"OEBPS", "OEBPS/cover.jpg", "cover.jpg"},
		{".", "cover.jpg", "cover.jpg"},
		{"OEBPS/a/b", "OEBPS/Images/cover.jpg", "../../Images/cover.jpg"},
		{"Text", "OEBPS/cover.jpg", "../OEBPS/cover.jpg"},
	} {
		if got := relativeZipPath(tc[0], tc[1]); got != tc[2] {
			t.Errorf("relativeZipPath(%q,%q) = %q, want %q", tc[0], tc[1], got, tc[2])
		}
	}
}

// Some packages write empty elements as <item …></item>. Removing only the
// opening tag leaves a stray </item> and an unparseable package: seen on a
// real library book.
func TestRepairEPUBDropsAnItemWrittenWithAClosingTag(t *testing.T) {
	opf := `<?xml version="1.0"?><package xmlns="http://www.idpf.org/2007/opf" version="2.0" unique-identifier="u"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>T</dc:title><dc:identifier id="u">x</dc:identifier><meta name="cover" content="cover-image"/></metadata>
<manifest>
<item id="t" href="t.xhtml" media-type="application/xhtml+xml"></item>
<item media-type="image/jpeg" href="images/Cover.jpg" id="old-cover"></item>
<item id="kept" href="images/Gone.jpg" media-type="image/jpeg"></item>
<item id="cover-image" href="cover.jpg" media-type="image/jpeg"/>
</manifest><spine><itemref idref="t"/><itemref idref="kept"/></spine><guide><reference type="old-cover" href="t.xhtml"/></guide></package>`
	p := buildRawEPUB(t, nil, zip.Store, opf, map[string]string{"OEBPS/t.xhtml": `<html/>`, "OEBPS/cover.jpg": "J"})
	got, err := RepairEPUB(p)
	if err != nil {
		t.Fatal(err)
	}
	after := entry(t, p, "OEBPS/content.opf")
	if !wellFormedXML(after) {
		t.Fatalf("package no longer parses:\n%s", after)
	}
	if len(got.DroppedItems) != 1 || got.DroppedItems[0] != "images/Cover.jpg" || strings.Contains(string(after), "Cover.jpg") {
		t.Errorf("dropped = %v\n%s", got.DroppedItems, after)
	}
	// An item the spine still refers to stays, and is reported.
	if !strings.Contains(string(after), `id="kept"`) || len(got.Unrepaired) != 1 {
		t.Errorf("a referenced item was dropped or not reported: %v\n%s", got.Unrepaired, after)
	}
}
