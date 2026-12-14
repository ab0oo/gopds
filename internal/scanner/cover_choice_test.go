/* SPDX-License-Identifier: MIT */

package scanner

import (
	"archive/zip"
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
)

// jpegOfSize makes a JPEG with the given dimensions, so a test can describe a
// book's artwork by shape the way the chooser sees it.
func jpegOfSize(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y += 7 {
		img.Set(y%w, y, color.RGBA{uint8(y), 0x40, 0x80, 0xff})
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 40}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func epubWithImages(t *testing.T, opf string, images map[string][]byte) []*zip.File {
	t.Helper()
	path := filepath.Join(t.TempDir(), "book.epub")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	write := func(name string, body []byte) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	write("mimetype", []byte("application/epub+zip"))
	write("META-INF/container.xml", []byte(`<container><rootfiles><rootfile full-path="ops/content.opf"/></rootfiles></container>`))
	write("ops/content.opf", []byte(opf))
	for name, body := range images {
		write(name, body)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r.File
}

// Catherine Coulter's Insidious, as the manifest actually reads it: no
// properties="cover-image", no <meta name="cover">, three images of almost
// identical shape, and the only clue in the whole document is the manifest id
// "my-cover-image" on an image named by ISBN.
//
// Geometry alone picks the title page here -- 1334/2000 is exactly the ideal
// 0.667 while the real cover's 0.6625 takes a penalty -- and it lost by 0.02%.
func TestInsidiousPicksTheCoverAndNotTheTitlePage(t *testing.T) {
	const opf = `<package version="3.0" unique-identifier="bid"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>Insidious</dc:title><dc:identifier id="bid">9781501150319</dc:identifier></metadata><manifest>
<item id="my-cover-image" href="images/9781501150319.jpg" media-type="image/jpeg"/>
<item id="bm01a" href="images/bm01.jpg" media-type="image/jpeg"/>
<item id="titlea" href="images/title.jpg" media-type="image/jpeg"/>
</manifest><spine/></package>`
	files := epubWithImages(t, opf, map[string][]byte{
		"ops/images/9781501150319.jpg": jpegOfSize(t, 1325, 2000),
		"ops/images/bm01.jpg":          jpegOfSize(t, 1353, 2000),
		"ops/images/title.jpg":         jpegOfSize(t, 1334, 2000),
	})

	// The shape-and-size scorer, on its own, gets this wrong. If that ever
	// stops being true the premise of this test has changed.
	if geo, _ := bestCoverInEPUB(files); geo == nil || filepath.Base(geo.Name) != "title.jpg" {
		name := "<none>"
		if geo != nil {
			name = filepath.Base(geo.Name)
		}
		t.Logf("note: geometry alone now picks %s, not the title page", name)
	}

	pick := chooseCoverInEPUB(files)
	if pick.File == nil {
		t.Fatal("no cover chosen at all")
	}
	if got := filepath.Base(pick.File.Name); got != "9781501150319.jpg" {
		t.Errorf("chose %s (rule %q); want the real cover, which the manifest id names", got, pick.Rule)
	}
}

func TestTheDeclarationOutranksGeometry(t *testing.T) {
	// The declared cover is the SMALLER, less ideally shaped image. It must
	// still win: the book is the authority on which image is its cover.
	const opf = `<package version="3.0"><metadata/><manifest>
<item id="c" href="images/real.jpg" media-type="image/jpeg" properties="cover-image"/>
<item id="ad" href="images/back05.jpg" media-type="image/jpeg"/>
</manifest><spine/></package>`
	files := epubWithImages(t, opf, map[string][]byte{
		"ops/images/real.jpg":   jpegOfSize(t, 600, 900),
		"ops/images/back05.jpg": jpegOfSize(t, 1334, 2000),
	})
	pick := chooseCoverInEPUB(files)
	if pick.File == nil || filepath.Base(pick.File.Name) != "real.jpg" {
		t.Fatalf("pick = %+v; the declared cover must outrank a better-shaped advertisement", pick)
	}
	if pick.Rule != "properties=cover-image" {
		t.Errorf("rule = %q; want the declaration", pick.Rule)
	}
}

func TestMetaNameCoverIsHonoured(t *testing.T) {
	const opf = `<package version="2.0"><metadata><meta name="cover" content="theone"/></metadata><manifest>
<item id="theone" href="images/9780062129567.jpg" media-type="image/jpeg"/>
<item id="ad" href="images/back05.jpg" media-type="image/jpeg"/>
</manifest><spine/></package>`
	files := epubWithImages(t, opf, map[string][]byte{
		"ops/images/9780062129567.jpg": jpegOfSize(t, 1200, 1800),
		"ops/images/back05.jpg":        jpegOfSize(t, 1334, 2000),
	})
	pick := chooseCoverInEPUB(files)
	if pick.File == nil || filepath.Base(pick.File.Name) != "9780062129567.jpg" {
		t.Fatalf("pick = %+v; <meta name=\"cover\"> was ignored", pick)
	}
}

// A declaration is trusted about intent, not about suitability: a book that
// names a 23x23 icon as its cover should not get a 23x23 cover.
func TestAnUnusableDeclaredCoverFallsThrough(t *testing.T) {
	const opf = `<package version="3.0"><metadata/><manifest>
<item id="c" href="images/facebook.jpg" media-type="image/jpeg" properties="cover-image"/>
<item id="real" href="images/9781501150319.jpg" media-type="image/jpeg"/>
</manifest><spine/></package>`
	files := epubWithImages(t, opf, map[string][]byte{
		"ops/images/facebook.jpg":      jpegOfSize(t, 23, 23),
		"ops/images/9781501150319.jpg": jpegOfSize(t, 1325, 2000),
	})
	pick := chooseCoverInEPUB(files)
	if pick.File == nil {
		t.Fatal("no cover chosen")
	}
	if filepath.Base(pick.File.Name) == "facebook.jpg" {
		t.Error("served a 23x23 icon because the document declared it")
	}
	if got := filepath.Base(pick.File.Name); got != "9781501150319.jpg" {
		t.Errorf("chose %s; want the usable image", got)
	}
}

// And what the book declares is reported as such, separately from what is
// actually on screen, so neither can be mistaken for the other.
func TestDeclaredIsReportedSeparatelyFromCurrent(t *testing.T) {
	const opf = `<package version="3.0"><metadata/><manifest>
<item id="c" href="images/real.jpg" media-type="image/jpeg" properties="cover-image"/>
<item id="t" href="images/title.jpg" media-type="image/jpeg"/>
</manifest><spine/></package>`
	dir := t.TempDir()
	path := filepath.Join(dir, "book.epub")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for _, e := range []struct {
		name string
		body []byte
	}{
		{"mimetype", []byte("application/epub+zip")},
		{"META-INF/container.xml", []byte(`<container><rootfiles><rootfile full-path="ops/content.opf"/></rootfiles></container>`)},
		{"ops/content.opf", []byte(opf)},
		{"ops/images/real.jpg", jpegOfSize(t, 1325, 2000)},
		{"ops/images/title.jpg", jpegOfSize(t, 1334, 2000)},
	} {
		w, err := zw.Create(e.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(e.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()

	opts, err := ListCoverOptions(path)
	if err != nil {
		t.Fatal(err)
	}
	var declared, withDigest int
	for _, o := range opts {
		if o.Declared {
			declared++
			if filepath.Base(o.ZipPath) != "real.jpg" {
				t.Errorf("declared flag on %s; want real.jpg", o.ZipPath)
			}
		}
		if o.Digest != "" {
			withDigest++
		}
		if o.IsCurrent {
			t.Error("ListCoverOptions must not claim a candidate is current; only a comparison with the cache can say that")
		}
	}
	if declared != 1 {
		t.Errorf("declared count = %d; want exactly one", declared)
	}
	if withDigest != len(opts) {
		t.Errorf("%d of %d candidates carry a digest; the caller needs all of them to identify the one on screen", withDigest, len(opts))
	}
}
