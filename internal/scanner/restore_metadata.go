// SPDX-License-Identifier: MIT

package scanner

import (
	"archive/zip"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Restoring Dublin Core elements that an earlier release deleted.
//
// Releases up to v0.1.0 rewrote single-valued fields by removing every
// occurrence and appending one, so a book carrying several dc:description,
// dc:language, dc:date, dc:publisher or dc:subject elements kept only one. The
// same rewrites stripped opf:scheme, opf:event, opf:role, opf:file-as and id
// from elements they re-emitted.
//
// Unlike the repairs in repair.go, this damage leaves no fingerprint: a book
// with one dc:language is indistinguishable from a book that always had one.
// The lost values are not recoverable from the file, nor from the catalogue --
// gopds only ever read the first element, so its database holds the same
// truncated value. A reference copy of the book from before the write is the
// only source, so this is deliberately not automatic.
//
// What it will not do is undo intended work. Titles were normalised, authors
// canonicalised and descriptions enriched by design, and those values must
// stand. So the restore only ever ADDS: an element whose text is missing is
// re-inserted, an element that lost its attributes gets them back, and no
// existing text is touched or removed.

// RestoredElement is one element put back.
type RestoredElement struct {
	Tag   string `json:"tag"`
	Value string `json:"value"`
}

// RestoredAttributes is one element whose open tag was recovered.
type RestoredAttributes struct {
	Tag   string `json:"tag"`
	Value string `json:"value"`
	From  string `json:"from"`
	To    string `json:"to"`
}

// MetadataRestoration reports what a restore changed, or would change.
type MetadataRestoration struct {
	Path       string               `json:"path"`
	Reference  string               `json:"reference"`
	Elements   []RestoredElement    `json:"elements,omitempty"`
	Attributes []RestoredAttributes `json:"attributes,omitempty"`
	Note       string               `json:"note,omitempty"`
}

// Needed reports whether the restore changes the file.
func (r MetadataRestoration) Needed() bool {
	return len(r.Elements) > 0 || len(r.Attributes) > 0
}

var elementOpenTag = regexp.MustCompile(`^<[^>]*>`)

// dcElement is one parsed element: its whole text, its open tag and its value.
type dcElement struct {
	whole string
	open  string
	value string
}

func parseDCElements(doc, tag string) []dcElement {
	re := regexp.MustCompile(fmt.Sprintf(`(?is)<(?:[A-Za-z_][\w.-]*:)?%s\b`+openTagAttrs+`>.*?</(?:[A-Za-z_][\w.-]*:)?%s\s*>`,
		regexp.QuoteMeta(tag), regexp.QuoteMeta(tag)))
	var out []dcElement
	for _, m := range re.FindAllString(doc, -1) {
		open := elementOpenTag.FindString(m)
		out = append(out, dcElement{whole: m, open: open, value: cleanXMLValue(string(stripTags([]byte(m))))})
	}
	return out
}

// attributeCount counts the attributes on an open tag, which is how "this
// element lost its opf:scheme" is recognised without enumerating every
// attribute name a package might legitimately carry.
func attributeCount(openTag string) int {
	return len(regexp.MustCompile(`[\w:.-]+\s*=\s*"[^"]*"`).FindAllString(openTag, -1))
}

// PlanMetadataRestore reports what restoring from reference would change,
// writing nothing.
func PlanMetadataRestore(epubPath, referencePath string) (MetadataRestoration, error) {
	res := MetadataRestoration{Path: epubPath, Reference: referencePath}
	cur, err := readOPFFromEPUB(epubPath)
	if err != nil {
		return res, fmt.Errorf("reading %s: %w", filepath.Base(epubPath), err)
	}
	ref, err := readOPFFromEPUB(referencePath)
	if err != nil {
		return res, fmt.Errorf("reading reference %s: %w", filepath.Base(referencePath), err)
	}
	curDoc, refDoc := string(cur), string(ref)

	for _, tag := range integrityTags {
		curEls := parseDCElements(curDoc, tag)
		refEls := parseDCElements(refDoc, tag)
		if len(refEls) == 0 {
			continue
		}
		// Only a DEFICIT in the element count means something was deleted. A
		// value that went missing while the count held is a rewrite, not a
		// loss -- the title was normalised, the author canonicalised, the
		// blurb enriched -- and re-adding the old text would both revert that
		// work and leave the field holding two contradictory values. An early
		// version of this did exactly that: it put "ride proud, rebel!" back
		// beside the normalised "Ride Proud, Rebel!".
		deficit := len(refEls) - len(curEls)
		if deficit > 0 {
			// Only a value the file no longer holds AT ALL is a loss worth
			// undoing. Counting copies instead treats "the reference had this
			// date twice and you have it once" as damage, which it is not:
			// five books in a 3,840-book library are in exactly that state,
			// and restoring them would add a redundant element and report it
			// as five recovered. It would also fight our own writer, which
			// deliberately drops a repeated value, so a write and a repair
			// would undo each other forever.
			have := map[string]struct{}{}
			for _, e := range curEls {
				have[e.value] = struct{}{}
			}
			for _, e := range refEls {
				if deficit == 0 {
					break
				}
				if e.value == "" {
					continue
				}
				if _, present := have[e.value]; present {
					continue
				}
				have[e.value] = struct{}{}
				res.Elements = append(res.Elements, RestoredElement{Tag: tag, Value: e.value})
				deficit--
			}
		}
		// Which surviving elements lost their attributes? Matched by value, so
		// an element whose text was legitimately rewritten is never touched.
		//
		// The reference's open tag is MERGED into the current one, never
		// substituted for it. Substituting loses whatever the current element
		// carries that the reference does not: one real book had
		// <dc:identifier id="bookid"> in the library and
		// <dc:identifier opf:scheme="ISBN"> in the backup, and adopting the
		// backup's tag because it had more attributes destroyed the id that
		// <package unique-identifier> resolves to. The write guard refused the
		// result, which is the only reason this was caught.
		byValue := map[string]string{}
		for _, e := range refEls {
			if prev, ok := byValue[e.value]; !ok || attributeCount(e.open) > attributeCount(prev) {
				byValue[e.value] = e.open
			}
		}
		for _, e := range curEls {
			refOpen, ok := byValue[e.value]
			if !ok || e.value == "" {
				// The text was legitimately rewritten -- enrichment replaced a
				// blurb, normalization fixed a title -- so the reference has
				// nothing to say about this element's VALUE and its semantic
				// attributes could describe something else entirely. A
				// namespace declaration is different: it states which
				// vocabulary the element belongs to, not what it says, and the
				// old writer dropped those too. Recover only those.
				if len(curEls) == 1 && len(refEls) == 1 {
					if merged := mergeOpenTag(e.open, namespaceAttrsOnly(refEls[0].open)); merged != e.open {
						res.Attributes = append(res.Attributes, RestoredAttributes{
							Tag: tag, Value: e.value, From: e.open, To: merged,
						})
					}
				}
				continue
			}
			merged := mergeOpenTag(e.open, refOpen)
			if merged != e.open {
				res.Attributes = append(res.Attributes, RestoredAttributes{
					Tag: tag, Value: e.value, From: e.open, To: merged,
				})
			}
		}
	}
	sort.SliceStable(res.Elements, func(i, j int) bool { return res.Elements[i].Tag < res.Elements[j].Tag })
	sort.SliceStable(res.Attributes, func(i, j int) bool { return res.Attributes[i].Tag < res.Attributes[j].Tag })
	return res, nil
}

// RestoreMetadataFrom puts back elements and attributes an earlier release
// deleted, taking them from a reference copy of the same book.
//
// Only additions are made. The result must pass the same no-regression check as
// any other write before it replaces the original, so a restore cannot itself
// lose anything -- including the values the file gained after the reference was
// taken.
func RestoreMetadataFrom(epubPath, referencePath string) (MetadataRestoration, error) {
	// Converge inside one call.
	//
	// A single pass is usually enough, but on real books it is not always:
	// restoring an element changes the document the next decision is made
	// against, and an attribute merge on an element sharing a value with
	// another is only applied once per pass. Leaving that to the operator --
	// "run it twice" -- is the kind of detail that gets forgotten and then
	// looks like the repair silently not working. The bound is small because
	// anything needing more than a few passes is a bug, not a slow
	// convergence, and should surface as one.
	const maxPasses = 4
	var all MetadataRestoration
	for pass := 0; pass < maxPasses; pass++ {
		res, err := restoreMetadataOnce(epubPath, referencePath)
		if err != nil {
			return all, err
		}
		if !res.Needed() {
			if pass == 0 {
				return res, nil
			}
			break
		}
		all.Path, all.Reference = res.Path, res.Reference
		all.Elements = append(all.Elements, res.Elements...)
		all.Attributes = append(all.Attributes, res.Attributes...)
	}
	// One more look, so a caller is told if it did not settle.
	if final, err := PlanMetadataRestore(epubPath, referencePath); err == nil && final.Needed() {
		all.Note = fmt.Sprintf("did not converge in %d passes; %d element(s) and %d attribute(s) still outstanding",
			maxPasses, len(final.Elements), len(final.Attributes))
	}
	return all, nil
}

func restoreMetadataOnce(epubPath, referencePath string) (MetadataRestoration, error) {
	plan, err := PlanMetadataRestore(epubPath, referencePath)
	if err != nil || !plan.Needed() {
		return plan, err
	}
	refDoc, err := readOPFFromEPUB(referencePath)
	if err != nil {
		return plan, err
	}

	applied, err := rewriteEPUBOPF(epubPath, func(doc []byte) ([]byte, error) {
		out := string(doc)
		// Attributes first: recovering an open tag does not move anything, so
		// the offsets the insertions below rely on stay meaningful.
		for _, a := range plan.Attributes {
			for _, e := range parseDCElements(out, a.Tag) {
				if e.value == a.Value && e.open == a.From {
					fixed := a.To + strings.TrimPrefix(e.whole, e.open)
					out = strings.Replace(out, e.whole, fixed, 1)
					break
				}
			}
		}
		for _, el := range plan.Elements {
			verbatim := ""
			for _, e := range parseDCElements(string(refDoc), el.Tag) {
				if e.value == el.Value {
					verbatim = e.whole
					break
				}
			}
			if verbatim == "" {
				continue
			}
			out = insertAfterLastOf(out, el.Tag, verbatim)
		}
		return []byte(out), nil
	})
	if err != nil {
		return plan, err
	}
	if applied == nil {
		plan.Note = "written, but the file could not be re-read"
	}
	return plan, nil
}

// insertAfterLastOf places an element next to its siblings, or before
// </metadata> when it has none, so related elements stay together and a reader
// that cares about document order sees something sane.
func insertAfterLastOf(doc, tag, element string) string {
	els := parseDCElements(doc, tag)
	if len(els) > 0 {
		last := els[len(els)-1].whole
		at := strings.LastIndex(doc, last)
		if at >= 0 {
			end := at + len(last)
			return doc[:end] + "\n" + element + doc[end:]
		}
	}
	if m := regexp.MustCompile(`(?i)</(?:[A-Za-z_][\w.-]*:)?metadata\s*>`).FindStringIndex(doc); m != nil {
		return doc[:m[0]] + element + "\n" + doc[m[0]:]
	}
	return doc + element
}

// ReferenceFor maps a library book onto its copy under a reference root,
// refusing anything that would reach outside that root.
func ReferenceFor(libraryRoot, referenceRoot, epubPath string) (string, bool) {
	rel, err := filepath.Rel(libraryRoot, epubPath)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", false
	}
	cand := filepath.Join(referenceRoot, rel)
	if _, ok := pathIsUnder(filepath.Clean(referenceRoot), cand); !ok {
		return "", false
	}
	info, err := os.Stat(cand)
	if err != nil || info.IsDir() {
		return "", false
	}
	if _, err := zip.OpenReader(cand); err != nil {
		return "", false
	}
	return cand, true
}

var attrPairRe = regexp.MustCompile(`([\w:.-]+)\s*=\s*"([^"]*)"`)

// mergeOpenTag returns cur's open tag with any attribute ref carries and cur
// lacks added to it.
//
// Attributes already on cur always win: the point is to recover what a write
// stripped, not to adopt the reference's version of an element. Empty-valued
// attributes are not worth carrying over -- a backup holding opf:event="" adds
// nothing but noise.
func mergeOpenTag(cur, ref string) string {
	have := map[string]bool{}
	for _, m := range attrPairRe.FindAllStringSubmatch(cur, -1) {
		have[strings.ToLower(m[1])] = true
	}
	var add []string
	for _, m := range attrPairRe.FindAllStringSubmatch(ref, -1) {
		name, value := m[1], m[2]
		if have[strings.ToLower(name)] || strings.TrimSpace(value) == "" {
			continue
		}
		add = append(add, fmt.Sprintf(`%s="%s"`, name, value))
	}
	if len(add) == 0 {
		return cur
	}
	// insert before the closing bracket, keeping any self-closing slash
	closing := ">"
	body := strings.TrimSuffix(cur, ">")
	if strings.HasSuffix(body, "/") {
		body = strings.TrimSuffix(body, "/")
		closing = "/>"
	}
	return strings.TrimRight(body, " ") + " " + strings.Join(add, " ") + closing
}

// namespaceAttrsOnly keeps just the xmlns declarations from an open tag.
func namespaceAttrsOnly(open string) string {
	var keep []string
	for _, m := range attrPairRe.FindAllStringSubmatch(open, -1) {
		if name := strings.ToLower(m[1]); name == "xmlns" || strings.HasPrefix(name, "xmlns:") {
			keep = append(keep, fmt.Sprintf(`%s="%s"`, m[1], m[2]))
		}
	}
	if len(keep) == 0 {
		return "<x>"
	}
	return "<x " + strings.Join(keep, " ") + ">"
}
