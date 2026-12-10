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
	re := regexp.MustCompile(fmt.Sprintf(`(?is)<(?:[A-Za-z_][\w.-]*:)?%s\b[^>]*>.*?</(?:[A-Za-z_][\w.-]*:)?%s\s*>`,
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
			have := map[string]int{}
			for _, e := range curEls {
				have[e.value]++
			}
			for _, e := range refEls {
				if deficit == 0 {
					break
				}
				if e.value == "" {
					continue
				}
				if have[e.value] > 0 {
					have[e.value]--
					continue
				}
				res.Elements = append(res.Elements, RestoredElement{Tag: tag, Value: e.value})
				deficit--
			}
		}
		// Which surviving elements lost their attributes? Matched by value, so
		// an element whose text was legitimately rewritten is never touched.
		byValue := map[string]string{}
		for _, e := range refEls {
			if prev, ok := byValue[e.value]; !ok || attributeCount(e.open) > attributeCount(prev) {
				byValue[e.value] = e.open
			}
		}
		for _, e := range curEls {
			refOpen, ok := byValue[e.value]
			if !ok || e.value == "" {
				continue
			}
			if attributeCount(refOpen) > attributeCount(e.open) {
				res.Attributes = append(res.Attributes, RestoredAttributes{
					Tag: tag, Value: e.value, From: e.open, To: refOpen,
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
