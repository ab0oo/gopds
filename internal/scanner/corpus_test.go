package scanner

import (
	"archive/zip"
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
)

// A corpus of the package-document shapes a real library actually contains,
// and a harness that drives every write path over each one.
//
// The counts in the comments come from mining 3,836 books. They are here
// because this corpus exists to stop me inventing the awkward cases from
// imagination: every bug this project shipped was in a shape that was already
// sitting in someone's library.
//
// The invariant asserted for every shape and every write path is the same one,
// and it is deliberately total: after a write, the file is either UNCHANGED
// (the write was refused) or changed only within the entries that write
// declared -- and in neither case may any Dublin Core element lose an
// instance, an attribute or a distinct value.

type corpusBook struct {
	name    string
	opfPath string
	entries [][2]string
}

const chapterXHTML = `<?xml version="1.0" encoding="utf-8"?>
<html xmlns="http://www.w3.org/1999/xhtml"><head><title>c</title></head>
<body><p>The chapter text that no write has any business touching.</p></body></html>`

func containerFor(opfPath string) string {
	return fmt.Sprintf(`<?xml version="1.0"?><container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container"><rootfiles><rootfile full-path="%s" media-type="application/oebps-package+xml"/></rootfiles></container>`, opfPath)
}

func book(name, opfPath, opf string, extra ...[2]string) corpusBook {
	entries := [][2]string{
		{"mimetype", "application/epub+zip"},
		{"META-INF/container.xml", containerFor(opfPath)},
		{opfPath, opf},
		{"Text/chapter1.xhtml", chapterXHTML},
	}
	entries = append(entries, extra...)
	return corpusBook{name: name, opfPath: opfPath, entries: entries}
}

func tinyJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 600, 900))
	for y := 0; y < 900; y++ {
		for x := 0; x < 600; x++ {
			img.Set(x, y, color.RGBA{uint8(x % 251), uint8(y % 241), 120, 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// corpus mirrors the shapes found in a real 3,836-book library.
func corpus() []corpusBook {
	const dcns = `xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:opf="http://www.idpf.org/2007/opf"`
	return []corpusBook{
		// package version 2.0 (3,137 books) with the common cover declaration
		book("epub2-meta-cover", "OEBPS/content.opf", `<package version="2.0" unique-identifier="uuid_id" xmlns="http://www.idpf.org/2007/opf"><metadata `+dcns+`>
<dc:title>Plain Two</dc:title>
<dc:creator opf:role="aut" opf:file-as="Author, An">An Author</dc:creator>
<dc:identifier id="uuid_id" opf:scheme="uuid">11111111-1111-1111-1111-111111111111</dc:identifier>
<dc:language>en</dc:language>
<meta name="cover" content="cover-img"/>
</metadata><manifest><item id="cover-img" href="images/cover.jpg" media-type="image/jpeg"/><item id="ch1" href="../Text/chapter1.xhtml" media-type="application/xhtml+xml"/></manifest><spine><itemref idref="ch1"/></spine></package>`,
			[2]string{"OEBPS/images/cover.jpg", "PLACEHOLDER"}),

		// package version 3.0 (653) with refines (523) and an EPUB3 subtitle,
		// which is why repeated dc:title (103) must survive a title write
		book("epub3-refines-subtitle", "OPS/package.opf", `<package version="3.0" unique-identifier="pub-id" xmlns="http://www.idpf.org/2007/opf"><metadata `+dcns+`>
<dc:title id="t1">Main Title</dc:title>
<dc:title id="t2">A Subtitle</dc:title>
<meta refines="#t1" property="title-type">main</meta>
<meta refines="#t2" property="title-type">subtitle</meta>
<dc:creator id="c1">First Author</dc:creator>
<dc:creator id="c2">Second Author</dc:creator>
<meta refines="#c1" property="role" scheme="marc:relators">aut</meta>
<dc:identifier id="pub-id" opf:scheme="ISBN">9780000000001</dc:identifier>
<dc:language>en-US</dc:language>
</metadata><manifest><item id="cv" href="cover.jpg" media-type="image/jpeg" properties="cover-image"/><item id="ch1" href="../Text/chapter1.xhtml" media-type="application/xhtml+xml"/></manifest><spine><itemref idref="ch1"/></spine></package>`,
			[2]string{"OPS/cover.jpg", "PLACEHOLDER"}),

		// repeated everything: dc:subject 2,141 / identifier 2,014 /
		// description 64 / date 107 / contributor 58
		book("repeated-fields", "content.opf", `<package version="2.0" unique-identifier="bid" xmlns="http://www.idpf.org/2007/opf"><metadata `+dcns+`>
<dc:title>Many Fields</dc:title>
<dc:creator opf:role="aut">A</dc:creator>
<dc:identifier id="bid" opf:scheme="uuid">22222222-2222-2222-2222-222222222222</dc:identifier>
<dc:identifier opf:scheme="MOBI-ASIN">B01ABCDEFG</dc:identifier>
<dc:identifier opf:scheme="calibre">33333333-3333-3333-3333-333333333333</dc:identifier>
<dc:description>Paragraph one.</dc:description>
<dc:description>Paragraph two.</dc:description>
<dc:description>Paragraph three.</dc:description>
<dc:date opf:event="publication">2014-01-30</dc:date>
<dc:date opf:event="modification">2020-02-02</dc:date>
<dc:subject>Fiction</dc:subject>
<dc:subject>Westerns</dc:subject>
<dc:contributor opf:role="edt">An Editor</dc:contributor>
<dc:contributor opf:role="ill">An Illustrator</dc:contributor>
<dc:publisher>A Publisher</dc:publisher>
<dc:language>en</dc:language>
</metadata><manifest><item id="ch1" href="Text/chapter1.xhtml" media-type="application/xhtml+xml"/></manifest><spine><itemref idref="ch1"/></spine></package>`),

		// self-closing Dublin Core elements (335 books, 8.8% of the library;
		// dc:format 187, dc:subject 144, dc:rights 92, dc:coverage 80).
		// `[^>]*>` matched these as opening tags, so an element pattern
		// anchored on one ran to the next closing tag of the same name and
		// swallowed every real element in between. The sweep over a real
		// library found it; none of the shapes above has one.
		book("self-closing-elements", "content.opf", `<package version="2.0" unique-identifier="bid" xmlns="http://www.idpf.org/2007/opf"><metadata `+dcns+`>
<dc:title>Hard Times</dc:title>
<dc:creator>Charles Dickens</dc:creator>
<dc:subject/>
<dc:description/>
<dc:format/>
<dc:coverage/>
<dc:rights>NONE</dc:rights>
<dc:identifier id="bid">9781101042199</dc:identifier>
<dc:subject>Classics</dc:subject>
<dc:language>en</dc:language>
</metadata><manifest><item id="ch1" href="Text/chapter1.xhtml" media-type="application/xhtml+xml"/></manifest><spine><itemref idref="ch1"/></spine></package>`),

		// contradictory dc:language (13) -- the ar-SA artifact
		book("contradictory-language", "content.opf", `<package version="2.0" unique-identifier="bid" xmlns="http://www.idpf.org/2007/opf"><metadata `+dcns+`>
<dc:title>Mislabelled</dc:title>
<dc:creator>An Author</dc:creator>
<dc:identifier id="bid">urn:uuid:4444</dc:identifier>
<dc:language>ar-SA</dc:language>
<dc:language>en-US</dc:language>
</metadata><manifest><item id="ch1" href="Text/chapter1.xhtml" media-type="application/xhtml+xml"/></manifest><spine><itemref idref="ch1"/></spine></package>`),

		// unique-identifier DANGLING (124) -- must stay editable
		book("dangling-unique-id", "content.opf", `<package version="2.0" unique-identifier="bookid" xmlns="http://www.idpf.org/2007/opf"><metadata `+dcns+`>
<dc:title>Dangling</dc:title>
<dc:creator>An Author</dc:creator>
<dc:identifier id="other-id" opf:scheme="ISBN">9780000000002</dc:identifier>
<dc:language>en</dc:language>
</metadata><manifest><item id="ch1" href="Text/chapter1.xhtml" media-type="application/xhtml+xml"/></manifest><spine><itemref idref="ch1"/></spine></package>`),

		// metadata without xmlns:dc (167), Dublin Core with no prefix
		book("no-dc-prefix", "content.opf", `<package version="2.0" unique-identifier="bid" xmlns="http://www.idpf.org/2007/opf"><metadata>
<title>Unprefixed</title>
<creator>An Author</creator>
<identifier id="bid">plain-id</identifier>
<language>en</language>
</metadata><manifest><item id="ch1" href="Text/chapter1.xhtml" media-type="application/xhtml+xml"/></manifest><spine><itemref idref="ch1"/></spine></package>`),

		// no unique-identifier (20), package version absent (38)
		book("no-version-no-uid", "content.opf", `<package xmlns="http://www.idpf.org/2007/opf"><metadata `+dcns+`>
<dc:title>Bare</dc:title>
<dc:creator>An Author</dc:creator>
<dc:language>en</dc:language>
</metadata><manifest><item id="ch1" href="Text/chapter1.xhtml" media-type="application/xhtml+xml"/></manifest><spine><itemref idref="ch1"/></spine></package>`),

		// no declared cover (227)
		book("no-cover", "content.opf", `<package version="2.0" unique-identifier="bid" xmlns="http://www.idpf.org/2007/opf"><metadata `+dcns+`>
<dc:title>Coverless</dc:title>
<dc:creator>An Author</dc:creator>
<dc:identifier id="bid">x</dc:identifier>
<dc:language>en</dc:language>
</metadata><manifest><item id="ch1" href="Text/chapter1.xhtml" media-type="application/xhtml+xml"/></manifest><spine><itemref idref="ch1"/></spine></package>`),
	}
}

// mimetypeLastCorpus covers the 50 books whose mimetype is not the first entry.
// They must stay writable: refusing them would make 50 real books uneditable.
func mimetypeNotFirst(b corpusBook) corpusBook {
	out := corpusBook{name: b.name + "-mimetype-last", opfPath: b.opfPath}
	for _, e := range b.entries {
		if e[0] != "mimetype" {
			out.entries = append(out.entries, e)
		}
	}
	out.entries = append(out.entries, [2]string{"mimetype", "application/epub+zip"})
	return out
}

func (b corpusBook) write(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, b.name+".epub")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for _, e := range b.entries {
		w, err := zw.Create(e[0])
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(e[1])); err != nil {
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
