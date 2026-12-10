// SPDX-License-Identifier: MIT

package scanner

import (
	"archive/zip"
	"bytes"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func buildCoverEPUB(t *testing.T, manifest, meta string, files map[string][]byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "b.epub")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, _ := zw.CreateHeader(&zip.FileHeader{Name: "mimetype", Method: zip.Store})
	_, _ = w.Write([]byte("application/epub+zip"))
	all := map[string][]byte{
		"META-INF/container.xml": []byte(`<?xml version="1.0"?><container xmlns="urn:oasis:names:tc:opendocument:xmlns:container" version="1.0"><rootfiles><rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/></rootfiles></container>`),
		"OEBPS/content.opf": []byte(`<?xml version="1.0"?><package xmlns="http://www.idpf.org/2007/opf" version="3.0" unique-identifier="u">
<metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>T</dc:title><dc:creator>A</dc:creator><dc:identifier id="u">x</dc:identifier>` + meta + `</metadata>
<manifest><item id="t" href="t.xhtml" media-type="application/xhtml+xml"/>` + manifest + `</manifest><spine><itemref idref="t"/></spine></package>`),
		"OEBPS/t.xhtml": []byte(`<html><body/></html>`),
	}
	for k, v := range files {
		all[k] = v
	}
	for name, body := range all {
		w, _ := zw.Create(name)
		_, _ = w.Write(body)
	}
	_ = zw.Close()
	_ = f.Close()
	return path
}

func entry(t *testing.T, path, name string) []byte {
	t.Helper()
	r, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, f := range r.File {
		if f.Name == name {
			rc, _ := f.Open()
			defer rc.Close()
			b, _ := io.ReadAll(rc)
			return b
		}
	}
	return nil
}

func encoded(t *testing.T, w, h int, asPNG bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	if asPNG {
		_ = png.Encode(&buf, img)
	} else {
		_ = jpeg.Encode(&buf, img, nil)
	}
	return buf.Bytes()
}

// An EPUB 3 cover-image declared as PNG stays a PNG at the same path, even
// when the new image arrives as JPEG.
func TestReplaceCoverImageInPlaceKeepsPathAndFormat(t *testing.T) {
	path := buildCoverEPUB(t,
		`<item id="c" href="images/My%20Cover.png" media-type="image/png" properties="cover-image"/>`, "",
		map[string][]byte{"OEBPS/images/My Cover.png": encoded(t, 10, 15, true)})
	opfBefore := entry(t, path, "OEBPS/content.opf")

	got, err := ReplaceCoverImageInPlace(path, encoded(t, 60, 90, false))
	if err != nil {
		t.Fatal(err)
	}
	if got != "OEBPS/images/My Cover.png" {
		t.Errorf("replaced %q", got)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(entry(t, path, "OEBPS/images/My Cover.png")))
	if err != nil || format != "png" || cfg.Width != 60 {
		t.Errorf("cover is %s %dx%d (%v), want a 60px png", format, cfg.Width, cfg.Height, err)
	}
	if !bytes.Equal(opfBefore, entry(t, path, "OEBPS/content.opf")) {
		t.Error("OPF changed")
	}
}

// A <meta name="cover"> that names an XHTML page, or a book with no
// declaration at all, has nothing to overwrite -- and filename guesses are
// not a declaration.
func TestReplaceCoverImageInPlaceRefusesWithoutADeclaredImage(t *testing.T) {
	cases := map[string]string{
		"meta names a page": buildCoverEPUB(t, `<item id="cp" href="cover.xhtml" media-type="application/xhtml+xml"/>`,
			`<meta name="cover" content="cp"/>`, map[string][]byte{"OEBPS/cover.xhtml": []byte("<html/>")}),
		"only a cover-ish filename": buildCoverEPUB(t, `<item id="i" href="cover.jpg" media-type="image/jpeg"/>`, "",
			map[string][]byte{"OEBPS/cover.jpg": encoded(t, 10, 15, false)}),
		"declared but absent": buildCoverEPUB(t, `<item id="c" href="gone.jpg" media-type="image/jpeg" properties="cover-image"/>`, "", nil),
	}
	for name, path := range cases {
		before, _ := os.ReadFile(path)
		if _, err := ReplaceCoverImageInPlace(path, encoded(t, 60, 90, false)); !errors.Is(err, ErrNoReplaceableCover) {
			t.Errorf("%s: err = %v, want ErrNoReplaceableCover", name, err)
		}
		if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
			t.Errorf("%s: file modified", name)
		}
	}
}
