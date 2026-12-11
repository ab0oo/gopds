// SPDX-License-Identifier: MIT

package scanner

import (
	"archive/zip"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"hash/crc32"
	"html"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Repairs for the damage earlier gopds releases did to EPUBs they wrote.
//
// Two bugs shipped in every release up to v0.1.0:
//
//   - Every rewrite re-created each entry through zip.Writer.CreateHeader,
//     which appends an extended-timestamp extra field (id 0x5455, 5 bytes of
//     data) each time. On the mimetype entry any extra field breaks the OCF
//     rule (epubcheck PKG-005), and a book rewritten n times carries n of
//     them.
//   - Writing a cover normalised the book onto a new cover.jpg: it deleted the
//     old cover image, replaced its manifest item with
//     <item id="cover-image" href="…cover.jpg" … properties="cover-image"/>
//     and left the book's cover page pointing at the deleted file. On an
//     EPUB 2 package that properties attribute is not allowed either.
//
// The repairs only act on what those bugs leave behind, recognised by their
// own fingerprints, and report anything else they find without touching it.

// EPUBRepair describes what RepairEPUB changed in one book, or what
// PlanEPUBRepair would change.
type EPUBRepair struct {
	// Mimetype: the mimetype entry carried gopds's timestamp fields (or was
	// compressed) and is rewritten stored, with no extra field.
	Mimetype bool `json:"mimetype,omitempty"`
	// CoverRefs are cover-page image references repointed from an image the
	// old cover writer deleted to the cover.jpg it put in its place.
	CoverRefs []CoverRefFix `json:"cover_refs,omitempty"`
	// DroppedItems are manifest hrefs for images the old cover writer
	// deleted but left declared.
	DroppedItems []string `json:"dropped_items,omitempty"`
	// EPUB2Properties: the properties="cover-image" attribute the old cover
	// writer added to an EPUB 2 package was removed.
	EPUB2Properties bool `json:"epub2_properties,omitempty"`
	// Unrepaired lists broken image references found in a gopds-written book
	// that the old writer cannot be shown to have caused. They are left alone.
	Unrepaired []string `json:"unrepaired,omitempty"`
}

// CoverRefFix is one repointed reference.
type CoverRefFix struct {
	Doc  string `json:"doc"`
	From string `json:"from"`
	To   string `json:"to"`
}

// Needed reports whether the repair changes the file.
func (r EPUBRepair) Needed() bool {
	return r.Mimetype || len(r.CoverRefs) > 0 || len(r.DroppedItems) > 0 || r.EPUB2Properties
}

// PlanEPUBRepair inspects an EPUB without writing to it.
func PlanEPUBRepair(epubPath string) (EPUBRepair, error) {
	reader, err := zip.OpenReader(epubPath)
	if err != nil {
		return EPUBRepair{}, err
	}
	defer reader.Close()
	plan, _, err := planRepair(reader.File)
	return plan, err
}

// RepairEPUB undoes the damage described above, in place. Every entry it does
// not repair is copied verbatim, and the result must pass the same
// no-regression check as any other rewrite before it replaces the original.
// A book with nothing to repair is not written.
func RepairEPUB(epubPath string) (EPUBRepair, error) {
	reader, err := zip.OpenReader(epubPath)
	if err != nil {
		return EPUBRepair{}, err
	}
	defer reader.Close()

	plan, contents, err := planRepair(reader.File)
	if err != nil || !plan.Needed() {
		return plan, err
	}

	tempFile, err := os.CreateTemp(filepath.Dir(epubPath), ".gopds-repair-*.epub")
	if err != nil {
		return plan, err
	}
	tempPath := tempFile.Name()
	keep := false
	defer func() {
		_ = tempFile.Close()
		if !keep {
			_ = os.Remove(tempPath)
		}
	}()

	writer := zip.NewWriter(tempFile)
	for i, f := range reader.File {
		var werr error
		switch {
		case i == 0 && plan.Mimetype:
			werr = writeCleanMimetype(writer, f)
		case contents[f.Name] != nil:
			h := reusedHeader(f)
			var dst io.Writer
			if dst, werr = writer.CreateHeader(&h); werr == nil {
				_, werr = dst.Write(contents[f.Name])
			}
		default:
			werr = copyEntryVerbatim(writer, f)
		}
		if werr != nil {
			_ = writer.Close()
			return plan, werr
		}
	}
	if err := writer.Close(); err != nil {
		return plan, err
	}
	if err := tempFile.Close(); err != nil {
		return plan, err
	}
	// The repair rewrote precisely the entries it built replacements for, plus
	// the mimetype it rewrites to satisfy OCF.
	repaired := map[string]bool{"mimetype": true}
	for name := range contents {
		repaired[name] = true
	}
	if err := assertNoRewriteRegression(epubPath, tempPath, WriteIntent{
		Entries: repaired,
		Reason:  "repair",
	}); err != nil {
		return plan, err
	}
	if err := preserveFileMode(epubPath, tempPath); err != nil {
		return plan, err
	}
	if err := os.Rename(tempPath, epubPath); err != nil {
		return plan, err
	}
	keep = true
	return plan, nil
}

// writeCleanMimetype writes the mimetype entry the way OCF requires: stored,
// no extra field, no data descriptor. CreateRaw is used because CreateHeader
// always adds a data descriptor to a file entry.
func writeCleanMimetype(w *zip.Writer, f *zip.File) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	body, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		return err
	}
	h := &zip.FileHeader{
		Name:               f.Name,
		Method:             zip.Store,
		ModifiedTime:       f.ModifiedTime,
		ModifiedDate:       f.ModifiedDate,
		CRC32:              crc32.ChecksumIEEE(body),
		CompressedSize64:   uint64(len(body)),
		UncompressedSize64: uint64(len(body)),
		CreatorVersion:     f.CreatorVersion,
		ReaderVersion:      f.ReaderVersion,
	}
	dst, err := w.CreateRaw(h)
	if err != nil {
		return err
	}
	_, err = dst.Write(body)
	return err
}

// onlyGoTimestampFields reports whether extra holds one or more of the
// extended-timestamp fields Go's zip writer adds (id 0x5455, 5 data bytes)
// and nothing else. Any other extra field came from some other tool.
func onlyGoTimestampFields(extra []byte) bool {
	if len(extra) == 0 {
		return false
	}
	for len(extra) > 0 {
		if len(extra) < 9 || binary.LittleEndian.Uint16(extra) != 0x5455 || binary.LittleEndian.Uint16(extra[2:]) != 5 {
			return false
		}
		extra = extra[9:]
	}
	return true
}

type repairPackage struct {
	Version  string `xml:"version,attr"`
	Metadata []struct {
		Name    string `xml:"name,attr"`
		Content string `xml:"content,attr"`
	} `xml:"metadata>meta"`
	Manifest []struct {
		ID         string `xml:"id,attr"`
		Href       string `xml:"href,attr"`
		MediaType  string `xml:"media-type,attr"`
		Properties string `xml:"properties,attr"`
	} `xml:"manifest>item"`
	Spine []struct {
		IDRef string `xml:"idref,attr"`
	} `xml:"spine>itemref"`
	Guide []struct {
		Type string `xml:"type,attr"`
		Href string `xml:"href,attr"`
	} `xml:"guide>reference"`
}

var (
	// imageRefAttr finds an attribute that can point at an image.
	imageRefAttr = regexp.MustCompile(`(?i)\b(?:src|xlink:href|href)\s*=\s*("[^"]*"|'[^']*')`)
	imageExt     = regexp.MustCompile(`(?i)\.(?:jpe?g|png|gif)$`)
	manifestItem = regexp.MustCompile(`(?is)<(?:[a-zA-Z_][\w.-]*:)?item\b[^>]*?/?>`)
	closingItem  = regexp.MustCompile(`(?is)^\s*</(?:[a-zA-Z_][\w.-]*:)?item\s*>`)
)

func planRepair(files []*zip.File) (EPUBRepair, map[string][]byte, error) {
	var plan EPUBRepair
	contents := map[string][]byte{}

	if len(files) > 0 && files[0].Name == "mimetype" && onlyGoTimestampFields(files[0].Extra) {
		plan.Mimetype = true
	}

	opfPath, err := findOPFPath(files)
	if err != nil {
		return plan, nil, err
	}
	if opfPath == "" {
		return plan, contents, nil
	}
	opfRaw, err := readZipEntry(files, opfPath)
	if err != nil {
		return plan, nil, err
	}
	var pkg repairPackage
	if err := xml.Unmarshal(opfRaw, &pkg); err != nil {
		// Not ours to fix; the mimetype repair alone still applies.
		return plan, contents, nil
	}

	names := map[string]*zip.File{}
	for _, f := range files {
		names[f.Name] = f
	}
	opfDir := path.Dir(opfPath)
	resolve := func(base, href string) string {
		href = html.UnescapeString(href)
		if u, err := url.PathUnescape(href); err == nil {
			href = u
		}
		if i := strings.IndexByte(href, '#'); i >= 0 {
			href = href[:i]
		}
		return path.Clean(path.Join(base, href))
	}

	// The old cover writer's fingerprint: its own manifest item, pointing at
	// a cover.jpg that exists, named by its own <meta name="cover">.
	coverPath := ""
	for _, it := range pkg.Manifest {
		if it.ID == "cover-image" && strings.EqualFold(path.Base(it.Href), "cover.jpg") {
			if p := resolve(opfDir, it.Href); names[p] != nil {
				coverPath = p
			}
		}
	}
	metaOK := false
	for _, m := range pkg.Metadata {
		if strings.EqualFold(m.Name, "cover") && m.Content == "cover-image" {
			metaOK = true
		}
	}
	if coverPath == "" || !metaOK {
		return plan, contents, nil
	}

	opf := string(opfRaw)

	// EPUB 2: drop the properties attribute from the old writer's own tag,
	// matched literally so nothing else in the package is touched.
	if strings.HasPrefix(strings.TrimSpace(pkg.Version), "2") {
		for _, m := range manifestItem.FindAllString(opf, -1) {
			if extractAttrValue(m, "id") == "cover-image" && strings.Contains(m, ` properties="cover-image"`) {
				opf = strings.Replace(opf, m, strings.Replace(m, ` properties="cover-image"`, "", 1), 1)
				plan.EPUB2Properties = true
			}
		}
	}

	// Images the package still declares but the archive lacks: the old
	// writer deleted a cover it found through <meta name="cover"> and left
	// its item behind.
	missingItems := map[string]bool{}
	byID := map[string]string{}
	for _, it := range pkg.Manifest {
		p := resolve(opfDir, it.Href)
		byID[it.ID] = p
		if strings.HasPrefix(strings.ToLower(it.MediaType), "image/") && names[p] == nil {
			missingItems[p] = true
			if next, ok := dropManifestItem(opf, it.ID); ok {
				opf = next
				plan.DroppedItems = append(plan.DroppedItems, it.Href)
			} else {
				plan.Unrepaired = append(plan.Unrepaired, "manifest item "+it.Href+" (missing, but still referenced or not removable cleanly)")
			}
		}
	}

	// Which documents are the cover page: the first spine item and anything
	// the guide calls the cover or title page.
	coverPages := map[string]bool{}
	if len(pkg.Spine) > 0 {
		coverPages[byID[pkg.Spine[0].IDRef]] = true
	}
	for _, g := range pkg.Guide {
		if t := strings.ToLower(g.Type); t == "cover" || t == "title-page" {
			coverPages[resolve(opfDir, g.Href)] = true
		}
	}

	var docs []string
	for _, it := range pkg.Manifest {
		mt := strings.ToLower(it.MediaType)
		if mt == "application/xhtml+xml" || mt == "text/html" {
			docs = append(docs, resolve(opfDir, it.Href))
		}
	}
	sort.Strings(docs)
	for _, doc := range docs {
		f := names[doc]
		if f == nil {
			continue
		}
		raw, err := readZipEntry(files, doc)
		if err != nil {
			return plan, nil, err
		}
		body := string(raw)
		changed := false
		newBody := imageRefAttr.ReplaceAllStringFunc(body, func(attr string) string {
			m := imageRefAttr.FindStringSubmatch(attr)
			quoted := m[1]
			val := quoted[1 : len(quoted)-1]
			if strings.Contains(val, ":") || !imageExt.MatchString(strings.SplitN(val, "#", 2)[0]) {
				return attr
			}
			target := resolve(path.Dir(doc), val)
			if names[target] != nil {
				return attr
			}
			deletedByUs := isPreferredCoverFilename(target) || missingItems[target] || coverPages[doc]
			if !deletedByUs {
				plan.Unrepaired = append(plan.Unrepaired, doc+" -> "+val)
				return attr
			}
			rel := relativeZipPath(path.Dir(doc), coverPath)
			plan.CoverRefs = append(plan.CoverRefs, CoverRefFix{Doc: doc, From: val, To: rel})
			changed = true
			escaped, _ := xmlEscape(rel)
			return strings.Replace(attr, quoted, quoted[:1]+escaped+quoted[:1], 1)
		})
		if changed && wellFormedXML(raw) && !wellFormedXML([]byte(newBody)) {
			// Cannot happen for an attribute-value swap, but a page is
			// never left less parseable than it was.
			return plan, nil, fmt.Errorf("repairing %s would leave it malformed", doc)
		}
		if changed {
			contents[f.Name] = []byte(newBody)
		}
	}

	if opf != string(opfRaw) {
		contents[opfPath] = []byte(opf)
	}
	return plan, contents, nil
}

// relativeZipPath is the href from a document in fromDir to target.
func relativeZipPath(fromDir, target string) string {
	if fromDir == "." || fromDir == "" {
		return target
	}
	from := strings.Split(fromDir, "/")
	to := strings.Split(target, "/")
	i := 0
	for i < len(from) && i < len(to)-1 && from[i] == to[i] {
		i++
	}
	parts := make([]string, 0, len(from)-i+len(to)-i)
	for range from[i:] {
		parts = append(parts, "..")
	}
	return strings.Join(append(parts, to[i:]...), "/")
}

// FormatRepair is a one-line summary for logs.
func FormatRepair(r EPUBRepair) string {
	var parts []string
	if r.Mimetype {
		parts = append(parts, "mimetype header")
	}
	if n := len(r.CoverRefs); n > 0 {
		parts = append(parts, fmt.Sprintf("%d cover reference(s)", n))
	}
	if n := len(r.DroppedItems); n > 0 {
		parts = append(parts, fmt.Sprintf("%d missing manifest image(s)", n))
	}
	if r.EPUB2Properties {
		parts = append(parts, "EPUB 2 cover attribute")
	}
	if n := len(r.Unrepaired); n > 0 {
		parts = append(parts, fmt.Sprintf("%d broken reference(s) left alone", n))
	}
	return strings.Join(parts, ", ")
}

// dropManifestItem removes the one manifest item with the given id, whether
// written <item …/> or <item …></item>. It refuses (ok false) when the id is
// referenced anywhere else in the package -- a spine itemref, a fallback, a
// guide or meta -- since removing it would leave that reference dangling, and
// when the element is not exactly one empty item.
func dropManifestItem(opf, id string) (string, bool) {
	var start, end int
	found := 0
	for _, loc := range manifestItem.FindAllStringIndex(opf, -1) {
		tag := opf[loc[0]:loc[1]]
		if extractAttrValue(tag, "id") != id {
			continue
		}
		found++
		start, end = loc[0], loc[1]
		if !strings.HasSuffix(tag, "/>") {
			// <item …></item>: the closing tag must follow, with nothing
			// but whitespace between.
			m := closingItem.FindStringIndex(opf[end:])
			if m == nil || m[0] != 0 {
				return opf, false
			}
			end += m[1]
		}
	}
	if found != 1 {
		return opf, false
	}
	rest := opf[:start] + opf[end:]
	// Attributes that point at a manifest id: spine itemrefs, fallbacks,
	// the NCX toc, media overlays, meta content (a cover) and refines.
	ref := regexp.MustCompile(`(?i)\b(?:idref|fallback|fallback-style|toc|media-overlay|content|refines)\s*=\s*["']#?` + regexp.QuoteMeta(id) + `["']`)
	if ref.MatchString(rest) {
		return opf, false
	}
	return rest, true
}
