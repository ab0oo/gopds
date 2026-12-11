/* SPDX-License-Identifier: MIT */

package scanner

import (
	"regexp"
	"strconv"
	"strings"
)

// EPUB3 says which series a book belongs to with belongs-to-collection:
//
//	<meta property="belongs-to-collection" id="c1">The Stormlight Archive</meta>
//	<meta refines="#c1" property="collection-type">series</meta>
//	<meta refines="#c1" property="group-position">2.5</meta>
//
// gopds read Calibre's proprietary calibre:series and ignored the spec's own
// field entirely. 35 books in a 3,840-book library carry it -- Brandon
// Sanderson's publisher sets it, fractional positions and all (Edgedancer is
// Stormlight 2.5) -- and their series was simply invisible.
//
// A collection may be a "set" rather than a "series": a boxed set is a
// packaging fact, not a reading order, so only series are taken.

var (
	epub3MetaRe = regexp.MustCompile(`(?is)<(?:[a-zA-Z_][\w.-]*:)?meta\b((?:[^>/]|/[^>])*)>(.*?)</(?:[a-zA-Z_][\w.-]*:)?meta\s*>`)
)

// epub3Collection is a series declared the EPUB3 way.
type epub3Collection struct {
	Name     string
	Position string
	// Kind is the collection-type: "series", "set", or empty when unstated.
	Kind string
}

// extractEPUB3Collection reads the first usable belongs-to-collection out of a
// metadata block. A collection explicitly typed as a set is skipped, and one
// with no type is taken, since the property's default use is a series.
func extractEPUB3Collection(metadata []byte) epub3Collection {
	type entry struct {
		id, name string
	}
	collections := []entry{}
	refines := map[string]map[string]string{}

	for _, m := range epub3MetaRe.FindAllSubmatch(metadata, -1) {
		attrs := string(m[1])
		value := cleanXMLValue(string(m[2]))
		property := strings.ToLower(strings.TrimSpace(extractAttrValue(attrs, "property")))
		refinesID := strings.TrimPrefix(strings.TrimSpace(extractAttrValue(attrs, "refines")), "#")

		switch {
		case property == "belongs-to-collection":
			collections = append(collections, entry{
				id:   strings.TrimSpace(extractAttrValue(attrs, "id")),
				name: value,
			})
		case refinesID != "" && property != "":
			if refines[refinesID] == nil {
				refines[refinesID] = map[string]string{}
			}
			refines[refinesID][property] = value
		}
	}

	for _, c := range collections {
		if c.name == "" {
			continue
		}
		r := refines[c.id]
		kind := strings.ToLower(strings.TrimSpace(r["collection-type"]))
		if kind == "set" {
			// A boxed set is how the books were sold, not what order they are
			// read in.
			continue
		}
		return epub3Collection{Name: c.name, Position: strings.TrimSpace(r["group-position"]), Kind: kind}
	}
	return epub3Collection{}
}

// setEPUB3Collection makes name and position the book's series, using the
// properties EPUB 3.3 defines and nothing else:
//
//	<meta property="belongs-to-collection" id="…">Name</meta>
//	<meta refines="#…" property="collection-type">series</meta>
//	<meta refines="#…" property="group-position">N</meta>
//
// gopds used to write <meta name="calibre:series">, which is a reader's
// private convention rather than part of any specification. Calibre's fields
// are still READ -- 847 books in one library carry them and that is where a
// curated collection's history lives -- but they are never written and never
// removed. What this project writes is the standard.
//
// An existing collection keeps its id, because <meta refines="#id"> points at
// it and moving it would dangle every refinement the publisher set.
func setEPUB3Collection(metadata, doc []byte, name, position string, remove, changed bool) ([]byte, bool) {
	name = strings.TrimSpace(name)
	position = strings.TrimSpace(position)

	existingID, existingName, found := findSeriesCollection(metadata)

	if name == "" && !remove {
		// The caller said nothing about the series, which is not the same as
		// asking for it to go. Reading an empty value as "delete" is the
		// mistake that cost four releases on the Dublin Core fields, and it
		// is not being repeated here: a write that never mentions the series
		// leaves it alone.
		return metadata, changed
	}

	if name == "" {
		// Clearing: take the collection and its refinements out together, so
		// no refines is left pointing at nothing.
		if !found {
			return metadata, changed
		}
		out := removeCollection(metadata, existingID)
		return out, true
	}

	if found {
		out := metadata
		if existingName != name {
			out = replaceCollectionName(out, existingID, name)
			changed = true
		}
		var touched bool
		out, touched = setRefinement(out, existingID, "collection-type", "series")
		changed = changed || touched
		out, touched = setRefinement(out, existingID, "group-position", position)
		return out, changed || touched
	}

	id := freeCollectionID(doc, metadata)
	esc, _ := xmlEscape(name)
	block := "\n<meta property=\"belongs-to-collection\" id=\"" + id + "\">" + esc + "</meta>" +
		"\n<meta refines=\"#" + id + "\" property=\"collection-type\">series</meta>"
	if position != "" {
		pesc, _ := xmlEscape(position)
		block += "\n<meta refines=\"#" + id + "\" property=\"group-position\">" + pesc + "</meta>"
	}
	return append(metadata, []byte(block)...), true
}

// findSeriesCollection returns the id and name of the first collection that is
// not a boxed set.
func findSeriesCollection(metadata []byte) (string, string, bool) {
	refines := map[string]map[string]string{}
	for _, m := range epub3MetaRe.FindAllSubmatch(metadata, -1) {
		attrs := string(m[1])
		id := strings.TrimPrefix(strings.TrimSpace(extractAttrValue(attrs, "refines")), "#")
		prop := strings.ToLower(strings.TrimSpace(extractAttrValue(attrs, "property")))
		if id == "" || prop == "" {
			continue
		}
		if refines[id] == nil {
			refines[id] = map[string]string{}
		}
		refines[id][prop] = cleanXMLValue(string(m[2]))
	}
	for _, m := range epub3MetaRe.FindAllSubmatch(metadata, -1) {
		attrs := string(m[1])
		if strings.ToLower(strings.TrimSpace(extractAttrValue(attrs, "property"))) != "belongs-to-collection" {
			continue
		}
		id := strings.TrimSpace(extractAttrValue(attrs, "id"))
		if strings.EqualFold(refines[id]["collection-type"], "set") {
			continue
		}
		return id, cleanXMLValue(string(m[2])), true
	}
	return "", "", false
}

// collectionElementRe matches one belongs-to-collection element by id.
func collectionElementRe(id string) *regexp.Regexp {
	return regexp.MustCompile(`(?is)<(?:[a-zA-Z_][\w.-]*:)?meta\b(?:[^>/]|/[^>])*\bid\s*=\s*["']` +
		regexp.QuoteMeta(id) + `["'](?:[^>/]|/[^>])*>(.*?)</(?:[a-zA-Z_][\w.-]*:)?meta\s*>`)
}

func refinementRe(id, property string) *regexp.Regexp {
	return regexp.MustCompile(`(?is)\s*<(?:[a-zA-Z_][\w.-]*:)?meta\b(?:[^>/]|/[^>])*\brefines\s*=\s*["']#` +
		regexp.QuoteMeta(id) + `["'](?:[^>/]|/[^>])*\bproperty\s*=\s*["']` +
		regexp.QuoteMeta(property) + `["'](?:[^>/]|/[^>])*>(.*?)</(?:[a-zA-Z_][\w.-]*:)?meta\s*>`)
}

func replaceCollectionName(metadata []byte, id, name string) []byte {
	re := collectionElementRe(id)
	loc := re.FindSubmatchIndex(metadata)
	if loc == nil {
		return metadata
	}
	esc, _ := xmlEscape(name)
	out := append([]byte(nil), metadata[:loc[2]]...)
	out = append(out, esc...)
	return append(out, metadata[loc[3]:]...)
}

// setRefinement writes one refinement of the collection, adding it when it is
// absent and removing it when value is empty.
func setRefinement(metadata []byte, id, property, value string) ([]byte, bool) {
	re := refinementRe(id, property)
	loc := re.FindSubmatchIndex(metadata)
	value = strings.TrimSpace(value)

	if loc == nil {
		if value == "" {
			return metadata, false
		}
		esc, _ := xmlEscape(value)
		return append(metadata, []byte("\n<meta refines=\"#"+id+"\" property=\""+property+"\">"+esc+"</meta>")...), true
	}
	if value == "" {
		out := append([]byte(nil), metadata[:loc[0]]...)
		return append(out, metadata[loc[1]:]...), true
	}
	if cleanXMLValue(string(metadata[loc[2]:loc[3]])) == value {
		return metadata, false
	}
	esc, _ := xmlEscape(value)
	out := append([]byte(nil), metadata[:loc[2]]...)
	out = append(out, esc...)
	return append(out, metadata[loc[3]:]...), true
}

// removeCollection deletes a collection and every refinement pointing at it.
func removeCollection(metadata []byte, id string) []byte {
	for _, property := range []string{"collection-type", "group-position"} {
		if loc := refinementRe(id, property).FindIndex(metadata); loc != nil {
			out := append([]byte(nil), metadata[:loc[0]]...)
			metadata = append(out, metadata[loc[1]:]...)
		}
	}
	if loc := collectionElementRe(id).FindIndex(metadata); loc != nil {
		out := append([]byte(nil), metadata[:loc[0]]...)
		metadata = append(out, metadata[loc[1]:]...)
	}
	return metadata
}

// freeCollectionID is an id no other element in the document already uses, so
// the refinements that point at it cannot resolve to something else.
func freeCollectionID(doc, metadata []byte) string {
	used := map[string]struct{}{}
	for _, src := range [][]byte{doc, metadata} {
		for _, m := range opfAnyIDRe.FindAllSubmatch(src, -1) {
			if len(m) > 1 {
				used[string(m[1])] = struct{}{}
			}
		}
	}
	for n := 1; ; n++ {
		id := "gopds-collection-" + strconv.Itoa(n)
		if _, taken := used[id]; !taken {
			return id
		}
	}
}

// primaryTitle is the book's title, which is not simply "the dc:title".
//
// EPUB 3 expresses a subtitle as a second dc:title and says which is which
// with a refinement:
//
//	<dc:title id="maintitle">City of the Dead</dc:title>
//	<dc:title id="subtitle">An Alex Delaware Novel</dc:title>
//	<meta property="title-type" refines="#maintitle">main</meta>
//	<meta property="title-type" refines="#subtitle">subtitle</meta>
//
// Decoding a repeated element into one string keeps the LAST one, so the
// catalogue showed "An Alex Delaware Novel" for every Alex Delaware book and
// "A Novel" for a shelf of Danielle Steel. 102 of the 103 books in a
// 3,840-book library that carry more than one dc:title had the wrong title --
// which also fed the series lookup and the metadata search, so neither could
// find anything.
//
// The rule: the element refined as the main title, or failing that the first
// one, which is what the specification calls primary.
func primaryTitle(metadata []byte) string {
	type titleEl struct{ id, value string }
	titles := []titleEl{}
	for _, m := range elementRe("dc:", "title").FindAllSubmatch(metadata, -1) {
		titles = append(titles, titleEl{
			id:    strings.TrimSpace(extractAttrValue(string(m[1]), "id")),
			value: cleanXMLValue(string(m[2])),
		})
	}
	if len(titles) == 0 {
		for _, m := range elementRe("", "title").FindAllSubmatch(metadata, -1) {
			titles = append(titles, titleEl{
				id:    strings.TrimSpace(extractAttrValue(string(m[1]), "id")),
				value: cleanXMLValue(string(m[2])),
			})
		}
	}

	kinds := map[string]string{}
	for _, m := range epub3MetaRe.FindAllSubmatch(metadata, -1) {
		attrs := string(m[1])
		if !strings.EqualFold(strings.TrimSpace(extractAttrValue(attrs, "property")), "title-type") {
			continue
		}
		id := strings.TrimPrefix(strings.TrimSpace(extractAttrValue(attrs, "refines")), "#")
		if id != "" {
			kinds[id] = strings.ToLower(cleanXMLValue(string(m[2])))
		}
	}

	for _, t := range titles {
		if t.value != "" && kinds[t.id] == "main" {
			return t.value
		}
	}
	for _, t := range titles {
		if t.value != "" {
			return t.value
		}
	}
	return ""
}
