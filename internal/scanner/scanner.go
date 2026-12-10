// SPDX-License-Identifier: MIT

package scanner

import (
	"archive/zip"
	"bytes"
	"database/sql"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/ab0oo/gopds/internal/database"
	"github.com/ab0oo/gopds/internal/normalize"
)

// EPUB internal XML structures
type Container struct {
	Rootfiles []struct {
		FullPath string `xml:"full-path,attr"`
	} `xml:"rootfiles>rootfile"`
}

type OPF struct {
	Title    string   `xml:"metadata>title"`
	Creators []string `xml:"metadata>creator"`
	// Creator is the primary author, set by ExtractMetadata. Decoding
	// repeated creators into one string kept the last, often a co-author.
	Creator     string   `xml:"-"`
	Description string   `xml:"metadata>description"`
	Subjects    []string `xml:"metadata>subject"`
	Identifiers []string `xml:"metadata>identifier"`
	Meta        []struct {
		Name    string `xml:"name,attr"`
		Content string `xml:"content,attr"`
	} `xml:"metadata>meta"`
	Manifest []struct {
		ID         string `xml:"id,attr"`
		Href       string `xml:"href,attr"`
		Properties string `xml:"properties,attr"`
		MediaType  string `xml:"media-type,attr"`
	} `xml:"manifest>item"`
}

type EPUBMetadata struct {
	Title  string `json:"title"`
	Author string `json:"author"`
	// Authors is every dc:creator in file order, with Author as the primary.
	// A caller that round-trips metadata needs the whole list, or writing back
	// what it read silently drops a book's co-authors.
	Authors    []string `json:"authors"`
	Language   string   `json:"language"`
	Identifier string   `json:"identifier"`
	// Identifiers is every dc:identifier in file order. Identifier is the
	// preferred one (an ISBN where there is one), not the only one.
	Identifiers []string `json:"identifiers"`
	Publisher   string   `json:"publisher"`
	Date        string   `json:"date"`
	Description string   `json:"description"`
	Subjects    []string `json:"subjects"`
	Series      string   `json:"series"`
	SeriesIndex string   `json:"series_index"`
}

type MetadataUpdate struct {
	Title    string
	Creator  string
	Language string
	// Creators, when non-empty, is the authoritative list of contributors and
	// takes precedence over Creator. It exists so a caller can edit a
	// co-authored book without the single-value field flattening it.
	Creators   []string
	Identifier string
	// Identifiers, when non-empty, is the authoritative list and takes
	// precedence over Identifier -- an ISBN and the reader's UUID can both be
	// kept deliberately rather than by accident.
	Identifiers []string
	Publisher   string
	Date        string
	Description string
	Subjects    []string
	Series      string
	SeriesIndex string
}

type CoverOption struct {
	ZipPath   string `json:"zip_path"`
	Name      string `json:"name"`
	MediaType string `json:"media_type"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	IsCurrent bool   `json:"is_current"`
}

var (
	errMetadataTagNotFound = errors.New("metadata section not found in OPF")
)

func ErrMetadataTagNotFound() error {
	return errMetadataTagNotFound
}

func ExtractMetadata(path string) (*OPF, error) {
	reader, err := zip.OpenReader(path)
	if err != nil {
		return nil, err
	}
	defer reader.Close()

	opfPath, err := findOPFPath(reader.File)
	if err != nil {
		return nil, err
	}
	if opfPath == "" {
		return nil, nil
	}

	for _, f := range reader.File {
		if f.Name == opfPath {
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			defer rc.Close()

			opfContent, err := io.ReadAll(rc)
			if err != nil {
				return nil, err
			}

			var opf OPF
			if err := xml.Unmarshal(opfContent, &opf); err != nil {
				return nil, err
			}
			if metaBlock, err := extractMetadataBlock(opfContent); err == nil {
				opf.Creator = primaryAuthor(metaBlock)
			}
			if opf.Creator == "" && len(opf.Creators) > 0 {
				opf.Creator = strings.TrimSpace(opf.Creators[0])
			}
			if len(opf.Subjects) == 0 {
				if metaBlock, err := extractMetadataBlock(opfContent); err == nil {
					opf.Subjects = extractAllTagValues(metaBlock, "subject")
				}
			} else {
				opf.Subjects = normalizeSubjectList(opf.Subjects)
			}
			return &opf, nil
		}
	}

	return nil, nil
}

func ExtractLiveMetadata(epubPath string) (*EPUBMetadata, error) {
	opfContent, _, err := readOPFContent(epubPath)
	if err != nil {
		return nil, err
	}

	metaBlock, err := extractMetadataBlock(opfContent)
	if err != nil {
		return nil, err
	}

	subjects := extractAllTagValues(metaBlock, "subject")
	identifier := extractPreferredIdentifier(metaBlock)

	return &EPUBMetadata{
		Title:       extractFirstTagValue(metaBlock, "title"),
		Author:      primaryAuthor(metaBlock),
		Authors:     extractAllTagValues(metaBlock, "creator"),
		Language:    extractFirstTagValue(metaBlock, "language"),
		Identifier:  identifier,
		Identifiers: extractAllTagValues(metaBlock, "identifier"),
		Publisher:   extractFirstTagValue(metaBlock, "publisher"),
		Date:        extractFirstTagValue(metaBlock, "date"),
		Description: extractFirstTagValue(metaBlock, "description"),
		Subjects:    subjects,
		Series:      extractMetaContentByName(metaBlock, "calibre:series"),
		SeriesIndex: extractMetaContentByName(metaBlock, "calibre:series_index"),
	}, nil
}

func UpdateEPUBMetadata(epubPath string, update MetadataUpdate) (*EPUBMetadata, error) {
	return rewriteEPUBOPF(epubPath, func(opf []byte) ([]byte, error) {
		return rewriteOPFMetadata(opf, update)
	})
}

// UpdateEPUBSeries writes only the series fields, leaving every other piece of
// metadata in the EPUB exactly as it was. Empty values remove the tags.
func UpdateEPUBSeries(epubPath, series, seriesIndex string) (*EPUBMetadata, error) {
	return rewriteEPUBOPF(epubPath, func(opf []byte) ([]byte, error) {
		return rewriteOPFSeries(opf, series, seriesIndex)
	})
}

func rewriteOPFSeries(opfContent []byte, series, seriesIndex string) ([]byte, error) {
	metadataInner, start, end, err := metadataInnerBlock(opfContent)
	if err != nil {
		return nil, err
	}

	// Copy first: setMetaNameContent appends, and metadataInner aliases the
	// OPF buffer, so appending in place would overwrite the bytes that follow.
	newInner := append([]byte(nil), metadataInner...)
	newInner, _ = setMetaNameContent(newInner, "calibre:series", series, false)
	newInner, _ = setMetaNameContent(newInner, "calibre:series_index", seriesIndex, false)

	result := make([]byte, 0, len(opfContent)-len(metadataInner)+len(newInner))
	result = append(result, opfContent[:start]...)
	result = append(result, newInner...)
	result = append(result, opfContent[end:]...)
	return result, nil
}

// copyEntryVerbatim copies a zip entry into w exactly as it was: the stored
// bytes and the original header, with no decompress/recompress round trip.
//
// Re-creating an entry through CreateHeader is not a neutral copy. Because
// the copied header carries a modification time, Go's writer appends an
// extended-timestamp extra field -- and on the mimetype entry that breaks
// the EPUB container rules (epubcheck PKG-005: the mimetype file must have
// no extra field), which strict readers enforce. It also needlessly
// recompresses every file in the book.
//
// Directory entries are the exception. Some EPUBs store them deflated, with a
// two-byte empty stream as their body, and the writer refuses raw data for a
// name ending in "/" ("zip: write to directory"). A directory has no content
// to preserve, so its header alone is re-created.
func copyEntryVerbatim(w *zip.Writer, f *zip.File) error {
	if strings.HasSuffix(f.Name, "/") {
		h := reusedHeader(f)
		_, err := w.CreateHeader(&h)
		return err
	}
	return w.Copy(f)
}

// reusedHeader returns a copy of f's header for an entry being re-created.
//
// Its Modified field is cleared on purpose. The reader fills Modified from the
// entry's timestamp, and CreateHeader turns a non-zero Modified into a new
// extended-timestamp extra field. With it zeroed, CreateHeader writes the
// original MS-DOS date and time fields unchanged, and the extra fields are the
// entry's own -- so a re-created header matches the original.
func reusedHeader(f *zip.File) zip.FileHeader {
	h := f.FileHeader
	h.Modified = time.Time{}
	return h
}

// rewriteEPUBOPF rebuilds the EPUB with its OPF document passed through
// rewrite, replacing the original atomically.
func rewriteEPUBOPF(epubPath string, rewrite func([]byte) ([]byte, error)) (*EPUBMetadata, error) {
	reader, err := zip.OpenReader(epubPath)
	if err != nil {
		return nil, err
	}
	defer reader.Close()

	opfPath, err := findOPFPath(reader.File)
	if err != nil {
		return nil, err
	}
	if opfPath == "" {
		return nil, fmt.Errorf("opf package document not found")
	}

	tempFile, err := os.CreateTemp(filepath.Dir(epubPath), ".gopds-*.epub")
	if err != nil {
		return nil, err
	}
	tempPath := tempFile.Name()
	cleanupTemp := true
	defer func() {
		tempFile.Close()
		if cleanupTemp {
			_ = os.Remove(tempPath)
		}
	}()

	writer := zip.NewWriter(tempFile)
	for _, f := range reader.File {
		if f.Name != opfPath {
			// Untouched entries are copied raw: same bytes, same header. See
			// copyEntryVerbatim for why re-creating them is not harmless.
			if err := copyEntryVerbatim(writer, f); err != nil {
				_ = writer.Close()
				return nil, err
			}
			continue
		}

		src, err := f.Open()
		if err != nil {
			_ = writer.Close()
			return nil, err
		}
		opfContent, err := io.ReadAll(src)
		src.Close()
		if err != nil {
			_ = writer.Close()
			return nil, err
		}

		updatedContent, err := rewrite(opfContent)
		if err != nil {
			_ = writer.Close()
			return nil, err
		}

		h := reusedHeader(f)
		dst, err := writer.CreateHeader(&h)
		if err != nil {
			_ = writer.Close()
			return nil, err
		}
		if _, err := dst.Write(updatedContent); err != nil {
			_ = writer.Close()
			return nil, err
		}
	}

	if err := writer.Close(); err != nil {
		return nil, err
	}
	if err := tempFile.Close(); err != nil {
		return nil, err
	}

	if err := assertNoRewriteRegression(epubPath, tempPath); err != nil {
		return nil, err
	}
	if err := preserveFileMode(epubPath, tempPath); err != nil {
		return nil, err
	}
	if err := os.Rename(tempPath, epubPath); err != nil {
		return nil, err
	}
	cleanupTemp = false

	return ExtractLiveMetadata(epubPath)
}

// preserveFileMode copies the original file's permission bits onto the
// replacement before it is renamed into place.
//
// os.CreateTemp makes 0600 files, and the rename carries that mode onto the
// library file. A whole library rewritten this way becomes readable only by
// the account the server runs as, locking out every other reader on the box.
// Ownership cannot be restored without privileges we do not have, so the mode
// is what we keep.
func preserveFileMode(originalPath, replacementPath string) error {
	info, err := os.Stat(originalPath)
	if err != nil {
		// A brand new file has no mode to inherit; leave the default alone.
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return os.Chmod(replacementPath, info.Mode().Perm())
}

func readOPFContent(epubPath string) ([]byte, string, error) {
	reader, err := zip.OpenReader(epubPath)
	if err != nil {
		return nil, "", err
	}
	defer reader.Close()

	opfPath, err := findOPFPath(reader.File)
	if err != nil {
		return nil, "", err
	}
	if opfPath == "" {
		return nil, "", fmt.Errorf("opf package document not found")
	}

	for _, f := range reader.File {
		if f.Name == opfPath {
			rc, err := f.Open()
			if err != nil {
				return nil, "", err
			}
			defer rc.Close()
			content, err := io.ReadAll(rc)
			if err != nil {
				return nil, "", err
			}
			return content, opfPath, nil
		}
	}

	return nil, "", fmt.Errorf("opf package document not found")
}

func findOPFPath(files []*zip.File) (string, error) {
	for _, f := range files {
		if f.Name == "META-INF/container.xml" {
			rc, err := f.Open()
			if err != nil {
				return "", err
			}
			defer rc.Close()

			var c Container
			if err := xml.NewDecoder(rc).Decode(&c); err != nil {
				return "", err
			}
			if len(c.Rootfiles) > 0 {
				return c.Rootfiles[0].FullPath, nil
			}
			return "", nil
		}
	}

	for _, f := range files {
		if strings.HasSuffix(strings.ToLower(f.Name), ".opf") {
			return f.Name, nil
		}
	}
	return "", nil
}

func rewriteOPFMetadata(opfContent []byte, update MetadataUpdate) ([]byte, error) {
	metadataInner, start, end, err := metadataInnerBlock(opfContent)
	if err != nil {
		return nil, err
	}

	changed := false
	// metadataInner points into the caller's OPF buffer. The setters below may
	// append to it, and appending to a slice that aliases the middle of a
	// larger buffer writes straight through into the bytes that follow --
	// </metadata> among them, which silently truncates the OPF. Give them a
	// buffer of their own. The old setters only escaped this by always
	// reallocating; one that legitimately returns its input unchanged must not
	// depend on that.
	newInner := append([]byte(nil), metadataInner...)

	newInner, changed = setSingleTag(newInner, "title", update.Title, changed)
	if len(update.Creators) > 0 {
		newInner, changed = setPrimaryTagList(newInner, "creator", update.Creators, changed)
	} else {
		newInner, changed = setPrimaryTag(newInner, "creator", update.Creator, changed)
	}
	newInner, changed = setSingleTag(newInner, "language", update.Language, changed)
	if len(update.Identifiers) > 0 {
		newInner, changed = setPrimaryTagList(newInner, "identifier", update.Identifiers, changed)
	} else {
		newInner, changed = setPrimaryTag(newInner, "identifier", update.Identifier, changed)
	}
	newInner, changed = setSingleTag(newInner, "publisher", update.Publisher, changed)
	newInner, changed = setSingleTag(newInner, "date", update.Date, changed)
	newInner, changed = setSingleTag(newInner, "description", update.Description, changed)
	newInner, changed = setMultiTag(newInner, "subject", update.Subjects, changed)
	newInner, changed = setMetaNameContent(newInner, "calibre:series", update.Series, changed)
	newInner, changed = setMetaNameContent(newInner, "calibre:series_index", update.SeriesIndex, changed)

	if !changed {
		return nil, errMetadataTagNotFound
	}

	result := make([]byte, 0, len(opfContent)-len(metadataInner)+len(newInner))
	result = append(result, opfContent[:start]...)
	result = append(result, newInner...)
	result = append(result, opfContent[end:]...)
	return result, nil
}

func metadataInnerBlock(content []byte) ([]byte, int, int, error) {
	// Some EPUBs namespace OPF tags (e.g. <opf:metadata>...</opf:metadata>).
	re := regexp.MustCompile(`(?is)<(?:[a-zA-Z_][\w.-]*:)?metadata\b[^>]*>(.*?)</(?:[a-zA-Z_][\w.-]*:)?metadata>`)
	idx := re.FindSubmatchIndex(content)
	if idx == nil || len(idx) < 4 {
		return nil, 0, 0, errMetadataTagNotFound
	}
	return content[idx[2]:idx[3]], idx[2], idx[3], nil
}

func extractMetadataBlock(content []byte) ([]byte, error) {
	inner, _, _, err := metadataInnerBlock(content)
	return inner, err
}

func extractFirstTagValue(metadata []byte, tag string) string {
	patterns := []*regexp.Regexp{
		regexp.MustCompile(fmt.Sprintf(`(?is)<dc:%s\b[^>]*>(.*?)</dc:%s>`, regexp.QuoteMeta(tag), regexp.QuoteMeta(tag))),
		regexp.MustCompile(fmt.Sprintf(`(?is)<%s\b[^>]*>(.*?)</%s>`, regexp.QuoteMeta(tag), regexp.QuoteMeta(tag))),
	}
	for _, re := range patterns {
		m := re.FindSubmatch(metadata)
		if len(m) >= 2 {
			return cleanXMLValue(string(m[1]))
		}
	}
	return ""
}

func extractAllTagValues(metadata []byte, tag string) []string {
	patterns := []*regexp.Regexp{
		regexp.MustCompile(fmt.Sprintf(`(?is)<dc:%s\b[^>]*>(.*?)</dc:%s>`, regexp.QuoteMeta(tag), regexp.QuoteMeta(tag))),
		regexp.MustCompile(fmt.Sprintf(`(?is)<%s\b[^>]*>(.*?)</%s>`, regexp.QuoteMeta(tag), regexp.QuoteMeta(tag))),
	}

	matches := make([][]byte, 0)
	for _, re := range patterns {
		for _, m := range re.FindAllSubmatch(metadata, -1) {
			if len(m) >= 2 {
				matches = append(matches, m[1])
			}
		}
	}

	out := make([]string, 0, len(matches))
	seen := map[string]struct{}{}
	for _, raw := range matches {
		v := cleanXMLValue(string(raw))
		if v == "" {
			continue
		}
		if _, exists := seen[v]; exists {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

func extractPreferredIdentifier(metadata []byte) string {
	patterns := []*regexp.Regexp{
		regexp.MustCompile(`(?is)<dc:identifier\b([^>]*)>(.*?)</dc:identifier>`),
		regexp.MustCompile(`(?is)<identifier\b([^>]*)>(.*?)</identifier>`),
	}

	first := ""
	for _, re := range patterns {
		matches := re.FindAllSubmatch(metadata, -1)
		for _, m := range matches {
			if len(m) < 3 {
				continue
			}
			attrs := strings.ToLower(string(m[1]))
			value := cleanXMLValue(string(m[2]))
			if value == "" {
				continue
			}
			if first == "" {
				first = value
			}
			if strings.Contains(attrs, "isbn") || strings.Contains(strings.ToLower(value), "isbn") {
				return value
			}
		}
	}

	return first
}

func extractMetaContentByName(metadata []byte, name string) string {
	re := regexp.MustCompile(`(?is)<(?:[a-zA-Z_][\w.-]*:)?meta\b([^>]*)/?>`)
	matches := re.FindAllSubmatch(metadata, -1)
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		attrs := string(m[1])
		metaName := strings.TrimSpace(strings.ToLower(extractAttrValue(attrs, "name")))
		if metaName != strings.ToLower(name) {
			continue
		}
		return cleanXMLValue(extractAttrValue(attrs, "content"))
	}
	return ""
}

func extractAttrValue(attrs, key string) string {
	doubleQuoted := regexp.MustCompile(fmt.Sprintf(`(?is)\b%s\s*=\s*"(.*?)"`, regexp.QuoteMeta(key)))
	if m := doubleQuoted.FindStringSubmatch(attrs); len(m) >= 2 {
		return m[1]
	}

	singleQuoted := regexp.MustCompile(fmt.Sprintf(`(?is)\b%s\s*=\s*'(.*?)'`, regexp.QuoteMeta(key)))
	if m := singleQuoted.FindStringSubmatch(attrs); len(m) >= 2 {
		return m[1]
	}

	return ""
}

func cleanXMLValue(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	re := regexp.MustCompile(`(?is)<[^>]+>`)
	s = re.ReplaceAllString(s, "")
	return strings.TrimSpace(html.UnescapeString(s))
}

func setSingleTag(metadata []byte, tag string, value string, changed bool) ([]byte, bool) {
	value = strings.TrimSpace(value)
	patterns := []struct {
		re     *regexp.Regexp
		prefix string
	}{
		{
			re:     regexp.MustCompile(fmt.Sprintf(`(?is)(<dc:%s\b[^>]*>)(.*?)(</dc:%s>)`, regexp.QuoteMeta(tag), regexp.QuoteMeta(tag))),
			prefix: "dc:" + tag,
		},
		{
			re:     regexp.MustCompile(fmt.Sprintf(`(?is)(<%s\b[^>]*>)(.*?)(</%s>)`, regexp.QuoteMeta(tag), regexp.QuoteMeta(tag))),
			prefix: tag,
		},
	}

	for _, p := range patterns {
		locs := p.re.FindAllSubmatchIndex(metadata, -1)
		if len(locs) == 0 {
			continue
		}

		// An empty value means "remove this field".
		if value == "" {
			out := append([]byte(nil), metadata...)
			for i := len(locs) - 1; i >= 0; i-- {
				out = append(out[:locs[i][0]], out[locs[i][1]:]...)
			}
			return out, true
		}

		// Already correct, and no duplicate to clear away: touch nothing.
		// Rewriting would cost the element its attributes and its position.
		// dc:title in particular carries the id that EPUB3 <meta refines="#id">
		// points at, and moving it to the end of the block dangles that
		// reference.
		if cleanXMLValue(string(metadata[locs[0][4]:locs[0][5]])) == value {
			return metadata, changed
		}

		// Rewrite only the FIRST element's text, keeping its open tag, and
		// leave any later ones alone. EPUB3 expresses a subtitle as a second
		// dc:title that <meta refines="#id"> points at, so deleting the extras
		// destroys the subtitle and dangles the reference.
		esc, _ := xmlEscape(value)
		out := append([]byte(nil), metadata...)
		l := locs[0]
		tail := append([]byte(nil), out[l[5]:]...)
		out = append(out[:l[4]], esc...)
		out = append(out, tail...)
		return out, true
	}

	if value != "" {
		escaped, _ := xmlEscape(value)
		metadata = append(metadata, []byte("\n<dc:"+tag+">"+escaped+"</dc:"+tag+">")...)
		return metadata, true
	}

	return metadata, changed
}

// setPrimaryTag updates the first occurrence of a repeatable Dublin Core
// element and leaves any later occurrences alone.
//
// EPUBs legitimately carry more than one <dc:creator> (co-authors,
// illustrators, translators) and more than one <dc:identifier> (a publisher
// ISBN alongside the reader's UUID). The editing API carries a single primary
// value for each, so replacing every occurrence deletes the rest: editing the
// author of a Niven & Barnes book used to drop Barnes from the file. Only the
// primary element's text is rewritten here, and its attributes (opf:role,
// opf:file-as, id) are preserved along with it.
//
// An empty value leaves the existing elements untouched, since a blank primary
// value means "no opinion" rather than "delete the contributors". Callers that
// genuinely want a single-valued field removed use setSingleTag.
func setPrimaryTag(metadata []byte, tag string, value string, changed bool) ([]byte, bool) {
	value = strings.TrimSpace(value)
	patterns := []*regexp.Regexp{
		regexp.MustCompile(fmt.Sprintf(`(?is)(<dc:%s\b[^>]*>)(.*?)(</dc:%s>)`, regexp.QuoteMeta(tag), regexp.QuoteMeta(tag))),
		regexp.MustCompile(fmt.Sprintf(`(?is)(<%s\b[^>]*>)(.*?)(</%s>)`, regexp.QuoteMeta(tag), regexp.QuoteMeta(tag))),
	}

	for _, re := range patterns {
		loc := re.FindSubmatchIndex(metadata)
		if loc == nil {
			continue
		}
		if value == "" {
			return metadata, changed
		}
		escaped, _ := xmlEscape(value)
		// loc[4]:loc[5] spans the inner text of the first match, so the open
		// tag with its attributes and every later element survive untouched.
		out := make([]byte, 0, len(metadata)+len(escaped))
		out = append(out, metadata[:loc[4]]...)
		out = append(out, escaped...)
		out = append(out, metadata[loc[5]:]...)
		return out, true
	}

	if value != "" {
		escaped, _ := xmlEscape(value)
		metadata = append(metadata, []byte("\n<dc:"+tag+">"+escaped+"</dc:"+tag+">")...)
		return metadata, true
	}

	return metadata, changed
}

// setPrimaryTagList writes an explicit, ordered list of values for a
// repeatable element.
//
// Every surviving element keeps its OWN open tag. That matters more than it
// looks: attributes like opf:scheme, opf:file-as and id live on the open tag,
// and the parsed []string the caller hands back carries none of them. Rewriting
// an element from its value alone silently downgrades
// `<dc:identifier opf:scheme="ISBN">...` to a bare `<dc:identifier>...`, and
// drops the id that <package unique-identifier> points at -- which makes the
// OPF structurally invalid.
//
// A caller that round-trips the parsed list back in unchanged therefore gets a
// no-op, not a rewrite.
func setPrimaryTagList(metadata []byte, tag string, values []string, changed bool) ([]byte, bool) {
	cleaned := make([]string, 0, len(values))
	seen := map[string]struct{}{}
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		cleaned = append(cleaned, v)
	}
	if len(cleaned) == 0 {
		return metadata, changed
	}

	patterns := []struct {
		re     *regexp.Regexp
		prefix string
	}{
		{re: regexp.MustCompile(fmt.Sprintf(`(?is)(<dc:%s\b[^>]*>)(.*?)(</dc:%s>)`, regexp.QuoteMeta(tag), regexp.QuoteMeta(tag))), prefix: "dc:" + tag},
		{re: regexp.MustCompile(fmt.Sprintf(`(?is)(<%s\b[^>]*>)(.*?)(</%s>)`, regexp.QuoteMeta(tag), regexp.QuoteMeta(tag))), prefix: tag},
	}

	for _, p := range patterns {
		locs := p.re.FindAllSubmatchIndex(metadata, -1)
		if len(locs) == 0 {
			continue
		}

		// The file may hold more elements than the parsed list does: reading
		// collapses equal values, so two elements sharing a value (the usual
		// uuid/calibre pair) come back as one. Compare as sets, and if the file
		// already says exactly this, leave every element untouched.
		existingSet := map[string]struct{}{}
		for _, l := range locs {
			existingSet[cleanXMLValue(string(metadata[l[4]:l[5]]))] = struct{}{}
		}
		if len(existingSet) == len(seen) {
			same := true
			for v := range seen {
				if _, ok := existingSet[v]; !ok {
					same = false
					break
				}
			}
			if same {
				return metadata, changed
			}
		}

		// Rewrite from the end so earlier offsets stay valid, reusing each
		// element's existing open tag.
		out := append([]byte(nil), metadata...)
		for i := len(locs) - 1; i >= 0; i-- {
			l := locs[i]
			if i < len(cleaned) {
				esc, _ := xmlEscape(cleaned[i])
				tail := append([]byte(nil), out[l[5]:]...)
				out = append(out[:l[4]], esc...)
				out = append(out, tail...)
				continue
			}
			out = append(out[:l[0]], out[l[1]:]...)
		}
		// Values with no element to land in get a fresh one; there is no
		// existing open tag to inherit, so a bare element is correct here.
		for _, v := range cleaned[min(len(locs), len(cleaned)):] {
			esc, _ := xmlEscape(v)
			out = append(out, []byte("\n<"+p.prefix+">"+esc+"</"+p.prefix+">")...)
		}
		return out, true
	}

	for _, v := range cleaned {
		esc, _ := xmlEscape(v)
		metadata = append(metadata, []byte("\n<dc:"+tag+">"+esc+"</dc:"+tag+">")...)
	}
	return metadata, true
}
func setMultiTag(metadata []byte, tag string, values []string, changed bool) ([]byte, bool) {
	prefix := "dc:" + tag
	dcRe := regexp.MustCompile(fmt.Sprintf(`(?is)<dc:%s\b[^>]*>.*?</dc:%s>`, regexp.QuoteMeta(tag), regexp.QuoteMeta(tag)))
	plainRe := regexp.MustCompile(fmt.Sprintf(`(?is)<%s\b[^>]*>.*?</%s>`, regexp.QuoteMeta(tag), regexp.QuoteMeta(tag)))
	if dcRe.Match(metadata) {
		metadata = dcRe.ReplaceAll(metadata, []byte(""))
		changed = true
	}
	if plainRe.Match(metadata) {
		metadata = plainRe.ReplaceAll(metadata, []byte(""))
		prefix = tag
		changed = true
	}

	cleaned := make([]string, 0, len(values))
	seen := map[string]struct{}{}
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		cleaned = append(cleaned, v)
	}

	for _, v := range cleaned {
		escaped, _ := xmlEscape(v)
		metadata = append(metadata, []byte("\n<"+prefix+">"+escaped+"</"+prefix+">")...)
		changed = true
	}

	return metadata, changed
}

func setMetaNameContent(metadata []byte, name, value string, changed bool) ([]byte, bool) {
	value = strings.TrimSpace(value)
	doubleQuoted := regexp.MustCompile(`(?is)<(?:[a-zA-Z_][\w.-]*:)?meta\b[^>]*name\s*=\s*"` + regexp.QuoteMeta(name) + `"[^>]*/?>`)
	singleQuoted := regexp.MustCompile(`(?is)<(?:[a-zA-Z_][\w.-]*:)?meta\b[^>]*name\s*=\s*'` + regexp.QuoteMeta(name) + `'[^>]*/?>`)
	if doubleQuoted.Match(metadata) {
		metadata = doubleQuoted.ReplaceAll(metadata, []byte(""))
		changed = true
	}
	if singleQuoted.Match(metadata) {
		metadata = singleQuoted.ReplaceAll(metadata, []byte(""))
		changed = true
	}

	if value != "" {
		escaped, _ := xmlEscape(value)
		metadata = append(metadata, []byte("\n<meta name=\""+name+"\" content=\""+escaped+"\"/>")...)
		changed = true
	}

	return metadata, changed
}

func xmlEscape(s string) (string, error) {
	var b bytes.Buffer
	if err := xml.EscapeText(&b, []byte(s)); err != nil {
		return "", err
	}
	return b.String(), nil
}

type Scanner struct {
	db *database.DB
	// seen holds every EPUB path the last Start walked, changed or not, so
	// a full rebuild can tell which rows no longer have a file.
	seen map[string]struct{}
}

func New(db *database.DB) *Scanner {
	return &Scanner{db: db}
}

// SeenPaths returns the EPUB paths found by the last Start.
func (s *Scanner) SeenPaths() map[string]struct{} {
	return s.seen
}

func (s *Scanner) Start(root string) error {
	realPath, err := filepath.EvalSymlinks(root)
	if err != nil {
		log.Printf("❌ Error resolving symlink %s: %v", root, err)
		return err
	}

	log.Printf("🚀 Starting scan of %s (resolved to: %s)...", root, realPath)
	start := time.Now()
	categorySource := resolveCategorySource()

	stats := scanStats{}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.db.BackfillRelPathsTx(tx, realPath); err != nil {
		return err
	}
	s.seen = map[string]struct{}{}

	err = filepath.WalkDir(realPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(strings.ToLower(d.Name()), ".epub") {
			return nil
		}
		s.seen[path] = struct{}{}
		info, _ := d.Info()
		return s.indexBookTx(tx, realPath, path, info, categorySource, &stats, false)
	})
	if err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return err
	}

	elapsed := time.Since(start)
	log.Printf("\n--- 🏁 Scan Complete (%v) ---", elapsed)
	log.Printf("Total Books Found:  %d", stats.Total)
	log.Printf("New/Updated:       %d", stats.Rescanned)
	if stats.Relinked > 0 {
		log.Printf("Moved (relinked):   %d", stats.Relinked)
	}
	log.Printf("Missing Metadata:   %d (Used filename instead)", stats.NoMeta)
	log.Printf("Missing Covers:     %d", stats.NoCover)
	log.Printf("Normalized:         %d", stats.Normalized)
	log.Printf("Needing Review:     %d", stats.Flagged)
	if stats.Rescanned > 0 {
		log.Printf("Avg Quality:        %d/100", stats.QualitySum/stats.Rescanned)
	}
	log.Printf("-------------------------------\n")

	return nil
}

func isPathCategoryEnabled() bool {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv("CATEGORY_FROM_PATH")))
	return raw == "1" || raw == "true" || raw == "yes" || raw == "on"
}

func isSubjectCategoryEnabled() bool {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv("CATEGORY_FROM_SUBJECT")))
	return raw == "1" || raw == "true" || raw == "yes" || raw == "on"
}

func resolveCategorySource() string {
	source := strings.ToLower(strings.TrimSpace(os.Getenv("CATEGORY_SOURCE")))
	switch source {
	case "path", "subject", "auto", "none":
		return source
	case "":
		// Backward compatibility with old toggles.
		if isSubjectCategoryEnabled() {
			return "subject"
		}
		if isPathCategoryEnabled() {
			return "path"
		}
		return "none"
	default:
		return "none"
	}
}

// BookCategories files a book under a category and subcategory the way a scan
// does, by CATEGORY_SOURCE: from its subjects, from its directory under the
// library root, or both. Callers that change a book's subjects without a scan
// use it to keep the stored category in step.
func BookCategories(root, bookPath string, subjects []string) (string, string) {
	if realRoot, err := filepath.EvalSymlinks(root); err == nil {
		root = realRoot
	}
	return categoriesFor(resolveCategorySource(), root, bookPath, subjects)
}

func categoriesFor(source, root, bookPath string, subjects []string) (string, string) {
	switch source {
	case "path":
		return categoriesFromPath(root, bookPath)
	case "subject":
		return categoriesFromSubjects(subjects)
	case "auto":
		if category, subcategory := categoriesFromSubjects(subjects); category != "" {
			return category, subcategory
		}
		return categoriesFromPath(root, bookPath)
	}
	return "", ""
}

func categoriesFromPath(root, bookPath string) (string, string) {
	root = filepath.Clean(root)
	bookPath = filepath.Clean(bookPath)
	rel, err := filepath.Rel(root, bookPath)
	if err != nil {
		return "", ""
	}
	dir := filepath.Dir(rel)
	if dir == "." || dir == string(filepath.Separator) {
		return "", ""
	}
	parts := strings.Split(filepath.ToSlash(dir), "/")
	if len(parts) == 0 {
		return "", ""
	}
	category := strings.TrimSpace(parts[0])
	subcategory := ""
	if len(parts) > 1 {
		subcategory = strings.TrimSpace(parts[1])
	}
	return category, subcategory
}

func categoriesFromSubjects(subjects []string) (string, string) {
	clean := normalizeSubjectList(subjects)
	if len(clean) == 0 {
		return "", ""
	}

	// Prefer a canonical genre so the browse list stays short and mergeable:
	// raw publisher subjects produce hundreds of near-duplicate categories.
	// The most specific raw subject becomes the subcategory.
	if genre := normalize.GenreFromSubjects(clean); genre != "" {
		return genre, canonicalSubcategory(clean, genre)
	}

	// Hierarchical subjects ("Fiction > Science Fiction") may still yield a
	// genre from a deeper level even when the whole string did not map.
	for _, sep := range []string{" > ", ">", "/", "|", "::", "»"} {
		if !strings.Contains(clean[0], sep) {
			continue
		}
		parts := normalizeSubjectList(strings.Split(clean[0], sep))
		if genre := normalize.GenreFromSubjects(parts); genre != "" {
			return genre, canonicalSubcategory(parts, genre)
		}
	}

	// Nothing mapped to a known genre. Leaving the book uncategorized is
	// better than creating a one-book category from a retailer tag or an
	// author name, which is what these unmapped subjects almost always are.
	return "", ""
}

func normalizeSubjectList(values []string) []string {
	out := make([]string, 0, len(values))
	seen := map[string]struct{}{}
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

func SaveCover(epubPath string, bookID int) error {
	reader, err := zip.OpenReader(epubPath)
	if err != nil {
		return err
	}
	defer reader.Close()

	// Pick the best artwork the EPUB actually contains, judged on shape and
	// size rather than on filename order. A sibling cover.jpg is used only when
	// it beats what is inside the book: those files are frequently a single
	// shared image copied across an author's whole directory tree, and are
	// often lower resolution than the real embedded cover.
	best, bestScore := bestCoverInEPUB(reader.File)

	localCoverPath := filepath.Join(filepath.Dir(epubPath), "cover.jpg")
	if info, statErr := os.Stat(localCoverPath); statErr == nil && !info.IsDir() {
		if raw, readErr := os.ReadFile(localCoverPath); readErr == nil {
			if cfg, _, cfgErr := image.DecodeConfig(bytes.NewReader(raw)); cfgErr == nil {
				sibScore := normalize.CoverScore("cover.jpg", cfg.Width, cfg.Height)
				if sibScore > 0 && sibScore >= bestScore {
					return saveExternalCover(localCoverPath, bookID)
				}
			}
		}
		// Sibling exists but is unusable or worse; fall through to the EPUB.
		if best == nil {
			return saveExternalCover(localCoverPath, bookID)
		}
	}

	if best != nil {
		return extractZipFile(best, bookID)
	}

	for _, f := range reader.File {
		if isPreferredCoverFilename(f.Name) {
			return extractZipFile(f, bookID)
		}
	}

	for _, f := range reader.File {
		low := strings.ToLower(f.Name)
		if (strings.Contains(low, "cover") || strings.Contains(low, "folder")) &&
			(strings.HasSuffix(low, ".jpg") || strings.HasSuffix(low, ".jpeg") || strings.HasSuffix(low, ".png")) {
			return extractZipFile(f, bookID)
		}
	}

	var opfPath string
	for _, f := range reader.File {
		if strings.HasSuffix(f.Name, ".opf") {
			opfPath = f.Name
			break
		}
	}

	if opfPath != "" {
		rc, _ := reader.Open(opfPath)
		var opf OPF
		xml.NewDecoder(rc).Decode(&opf)
		rc.Close()

		var coverHref string
		for _, item := range opf.Manifest {
			if strings.Contains(item.Properties, "cover-image") {
				coverHref = item.Href
				break
			}
		}
		if coverHref == "" {
			var coverID string
			for _, m := range opf.Meta {
				if m.Name == "cover" {
					coverID = m.Content
					break
				}
			}
			if coverID != "" {
				for _, item := range opf.Manifest {
					if item.ID == coverID {
						coverHref = item.Href
						break
					}
				}
			}
		}

		if coverHref != "" {
			baseDir := filepath.Dir(opfPath)
			fullCoverPath := filepath.ToSlash(filepath.Join(baseDir, coverHref))
			for _, f := range reader.File {
				if f.Name == fullCoverPath || f.Name == coverHref {
					return extractZipFile(f, bookID)
				}
			}
		}
	}

	return fmt.Errorf("no cover found for %s", epubPath)
}

func ListCoverOptions(epubPath string) ([]CoverOption, error) {
	reader, err := zip.OpenReader(epubPath)
	if err != nil {
		return nil, err
	}
	defer reader.Close()

	opfPath, err := findOPFPath(reader.File)
	if err != nil {
		return nil, err
	}
	if opfPath == "" {
		return nil, fmt.Errorf("opf package document not found")
	}

	opfContent, err := readZipEntry(reader.File, opfPath)
	if err != nil {
		return nil, err
	}
	var opf OPF
	if err := xml.Unmarshal(opfContent, &opf); err != nil {
		return nil, err
	}

	opfDir := filepath.Dir(opfPath)
	currentCoverPath := detectCurrentCoverZipPath(opf, opfDir)

	all := make([]CoverOption, 0, 12)
	suitable := make([]CoverOption, 0, 8)

	for _, item := range opf.Manifest {
		mt := strings.ToLower(strings.TrimSpace(item.MediaType))
		if mt != "image/jpeg" && mt != "image/jpg" && mt != "image/png" {
			continue
		}
		zipPath := normalizeZipPath(filepath.Join(opfDir, item.Href))
		if zipPath == "" {
			continue
		}

		raw, err := readZipEntry(reader.File, zipPath)
		if err != nil {
			continue
		}

		cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
		if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
			continue
		}

		opt := CoverOption{
			ZipPath:   zipPath,
			Name:      filepath.Base(zipPath),
			MediaType: mt,
			Width:     cfg.Width,
			Height:    cfg.Height,
			IsCurrent: zipPath == currentCoverPath,
		}
		all = append(all, opt)
		if isSuitableCoverDimension(cfg.Width, cfg.Height) {
			suitable = append(suitable, opt)
		}
	}

	if len(suitable) > 0 {
		return suitable, nil
	}
	return all, nil
}

func ReadCoverOption(epubPath, zipPath string) ([]byte, string, error) {
	reader, err := zip.OpenReader(epubPath)
	if err != nil {
		return nil, "", err
	}
	defer reader.Close()

	normalized := normalizeZipPath(zipPath)
	if normalized == "" {
		return nil, "", fmt.Errorf("invalid cover path")
	}

	for _, f := range reader.File {
		if normalizeZipPath(f.Name) != normalized {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, "", err
		}
		defer rc.Close()
		b, err := io.ReadAll(rc)
		if err != nil {
			return nil, "", err
		}
		return b, mediaTypeFromPath(f.Name), nil
	}

	return nil, "", os.ErrNotExist
}

func WriteCoverToEPUB(epubPath, selectedZipPath string) error {
	reader, err := zip.OpenReader(epubPath)
	if err != nil {
		return err
	}
	defer reader.Close()

	opfPath, err := findOPFPath(reader.File)
	if err != nil {
		return err
	}
	if opfPath == "" {
		return fmt.Errorf("opf package document not found")
	}
	opfContent, err := readZipEntry(reader.File, opfPath)
	if err != nil {
		return err
	}
	var opf OPF
	if err := xml.Unmarshal(opfContent, &opf); err != nil {
		return err
	}
	opfDir := filepath.Dir(opfPath)
	canonicalCoverPath := normalizeZipPath(filepath.Join(opfDir, "cover.jpg"))
	canonicalHref := relativeHrefFromOPFDir(opfDir, canonicalCoverPath)
	updatedOPF, err := rewriteOPFCoverReference(opfContent, canonicalHref)
	if err != nil {
		return err
	}

	selectedRaw, err := readZipEntry(reader.File, normalizeZipPath(selectedZipPath))
	if err != nil {
		return err
	}

	img, _, err := image.Decode(bytes.NewReader(selectedRaw))
	if err != nil {
		return fmt.Errorf("selected cover decode failed: %w", err)
	}

	rewritten, err := encodeImageForMediaType(img, "image/jpeg", canonicalCoverPath)
	if err != nil {
		return err
	}

	return writeNormalizedCoverToEPUB(epubPath, opfPath, opf, opfDir, updatedOPF, rewritten)
}

func WriteCoverBytesToEPUB(epubPath string, imageBytes []byte) error {
	reader, err := zip.OpenReader(epubPath)
	if err != nil {
		return err
	}
	defer reader.Close()

	opfPath, err := findOPFPath(reader.File)
	if err != nil {
		return err
	}
	if opfPath == "" {
		return fmt.Errorf("opf package document not found")
	}
	opfContent, err := readZipEntry(reader.File, opfPath)
	if err != nil {
		return err
	}
	var opf OPF
	if err := xml.Unmarshal(opfContent, &opf); err != nil {
		return err
	}
	opfDir := filepath.Dir(opfPath)
	canonicalCoverPath := normalizeZipPath(filepath.Join(opfDir, "cover.jpg"))
	canonicalHref := relativeHrefFromOPFDir(opfDir, canonicalCoverPath)
	updatedOPF, err := rewriteOPFCoverReference(opfContent, canonicalHref)
	if err != nil {
		return err
	}

	img, _, err := image.Decode(bytes.NewReader(imageBytes))
	if err != nil {
		return fmt.Errorf("remote cover decode failed: %w", err)
	}
	rewritten, err := encodeImageForMediaType(img, "image/jpeg", canonicalCoverPath)
	if err != nil {
		return err
	}
	return writeNormalizedCoverToEPUB(epubPath, opfPath, opf, opfDir, updatedOPF, rewritten)
}

func writeNormalizedCoverToEPUB(epubPath, opfPath string, opf OPF, opfDir string, updatedOPF []byte, rewritten []byte) error {
	reader, err := zip.OpenReader(epubPath)
	if err != nil {
		return err
	}
	defer reader.Close()

	canonicalCoverPath := normalizeZipPath(filepath.Join(opfDir, "cover.jpg"))

	tempFile, err := os.CreateTemp(filepath.Dir(epubPath), ".gopds-cover-*.epub")
	if err != nil {
		return err
	}
	tempPath := tempFile.Name()
	cleanupTemp := true
	defer func() {
		_ = tempFile.Close()
		if cleanupTemp {
			_ = os.Remove(tempPath)
		}
	}()

	writer := zip.NewWriter(tempFile)
	removePaths := collectExistingCoverPaths(opf, opfDir)
	delete(removePaths, canonicalCoverPath)

	wroteCover := false
	wroteOPF := false
	for _, f := range reader.File {
		normalized := normalizeZipPath(f.Name)

		if normalized == normalizeZipPath(opfPath) {
			h := reusedHeader(f)
			dst, err := writer.CreateHeader(&h)
			if err != nil {
				_ = writer.Close()
				return err
			}
			if _, err := dst.Write(updatedOPF); err != nil {
				_ = writer.Close()
				return err
			}
			wroteOPF = true
			continue
		}

		if normalized == canonicalCoverPath {
			h := reusedHeader(f)
			dst, err := writer.CreateHeader(&h)
			if err != nil {
				_ = writer.Close()
				return err
			}
			if _, err := dst.Write(rewritten); err != nil {
				_ = writer.Close()
				return err
			}
			wroteCover = true
			continue
		}

		if _, drop := removePaths[normalized]; drop {
			continue
		}

		if err := copyEntryVerbatim(writer, f); err != nil {
			_ = writer.Close()
			return err
		}
	}

	if !wroteOPF {
		_ = writer.Close()
		return fmt.Errorf("opf package document missing during rewrite")
	}
	if !wroteCover {
		dst, err := writer.Create(canonicalCoverPath)
		if err != nil {
			_ = writer.Close()
			return err
		}
		if _, err := dst.Write(rewritten); err != nil {
			_ = writer.Close()
			return err
		}
	}

	if err := writer.Close(); err != nil {
		return err
	}
	if err := tempFile.Close(); err != nil {
		return err
	}
	if err := assertNoRewriteRegression(epubPath, tempPath); err != nil {
		return err
	}
	if err := preserveFileMode(epubPath, tempPath); err != nil {
		return err
	}
	if err := os.Rename(tempPath, epubPath); err != nil {
		return err
	}
	cleanupTemp = false
	return nil
}

func ConvertImageToJPEG(raw []byte) ([]byte, error) {
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: 90}); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func isSuitableCoverDimension(width, height int) bool {
	if width < 240 || height < 320 {
		return false
	}
	ratio := float64(width) / float64(height)
	return ratio >= 0.55 && ratio <= 0.85
}

func detectCurrentCoverZipPath(opf OPF, opfDir string) string {
	for _, item := range opf.Manifest {
		p := normalizeZipPath(filepath.Join(opfDir, item.Href))
		if isPreferredCoverFilename(p) {
			return p
		}
	}

	for _, item := range opf.Manifest {
		if strings.Contains(strings.ToLower(item.Properties), "cover-image") {
			return normalizeZipPath(filepath.Join(opfDir, item.Href))
		}
	}

	var coverID string
	for _, m := range opf.Meta {
		if strings.EqualFold(strings.TrimSpace(m.Name), "cover") {
			coverID = strings.TrimSpace(m.Content)
			break
		}
	}
	if coverID != "" {
		for _, item := range opf.Manifest {
			if strings.TrimSpace(item.ID) == coverID {
				return normalizeZipPath(filepath.Join(opfDir, item.Href))
			}
		}
	}
	return ""
}

func resolveWritableCoverTarget(opf OPF, opfDir string) (string, string) {
	for _, item := range opf.Manifest {
		p := normalizeZipPath(filepath.Join(opfDir, item.Href))
		if !isPreferredCoverFilename(p) {
			continue
		}
		mt := strings.ToLower(strings.TrimSpace(item.MediaType))
		if mt == "" {
			mt = mediaTypeFromPath(p)
		}
		return p, mt
	}

	current := detectCurrentCoverZipPath(opf, opfDir)
	if current != "" {
		for _, item := range opf.Manifest {
			p := normalizeZipPath(filepath.Join(opfDir, item.Href))
			if p == current {
				return current, strings.ToLower(strings.TrimSpace(item.MediaType))
			}
		}
		return current, mediaTypeFromPath(current)
	}

	for _, item := range opf.Manifest {
		mt := strings.ToLower(strings.TrimSpace(item.MediaType))
		if mt == "image/jpeg" || mt == "image/jpg" || mt == "image/png" {
			return normalizeZipPath(filepath.Join(opfDir, item.Href)), mt
		}
	}
	return "", ""
}

func collectExistingCoverPaths(opf OPF, opfDir string) map[string]struct{} {
	out := map[string]struct{}{}

	for _, item := range opf.Manifest {
		p := normalizeZipPath(filepath.Join(opfDir, item.Href))
		if p == "" {
			continue
		}
		lprops := strings.ToLower(strings.TrimSpace(item.Properties))
		if strings.Contains(lprops, "cover-image") || isPreferredCoverFilename(p) {
			out[p] = struct{}{}
		}
	}

	current := detectCurrentCoverZipPath(opf, opfDir)
	if current != "" {
		out[current] = struct{}{}
	}

	return out
}

func relativeHrefFromOPFDir(opfDir, fullPath string) string {
	opfDir = normalizeZipPath(opfDir)
	fullPath = normalizeZipPath(fullPath)
	if opfDir == "" || opfDir == "." {
		return fullPath
	}
	prefix := opfDir + "/"
	if strings.HasPrefix(fullPath, prefix) {
		return strings.TrimPrefix(fullPath, prefix)
	}
	return filepath.Base(fullPath)
}

func rewriteOPFCoverReference(opfContent []byte, canonicalHref string) ([]byte, error) {
	updated := opfContent

	// Normalize metadata cover marker to a single <meta name="cover" content="cover-image"/>.
	metaInner, mStart, mEnd, err := metadataInnerBlock(updated)
	if err != nil {
		return nil, err
	}
	metaTagRe := regexp.MustCompile(`(?is)<(?:[a-zA-Z_][\w.-]*:)?meta\b[^>]*?/?>`)
	newMeta := metaTagRe.ReplaceAllFunc(metaInner, func(tag []byte) []byte {
		attrs := string(tag)
		name := strings.ToLower(strings.TrimSpace(extractAttrValue(attrs, "name")))
		if name == "cover" {
			return []byte("")
		}
		return tag
	})
	newMeta = append(newMeta, []byte(``+"\n"+`<meta name="cover" content="cover-image"/>`)...)

	updated = append(append([]byte{}, updated[:mStart]...), append(newMeta, updated[mEnd:]...)...)

	// Normalize manifest cover marker to a single canonical cover item.
	manifestRe := regexp.MustCompile(`(?is)<manifest\b[^>]*>(.*?)</manifest>`)
	manifestIdx := manifestRe.FindSubmatchIndex(updated)
	if manifestIdx == nil || len(manifestIdx) < 4 {
		return nil, fmt.Errorf("manifest section not found in OPF")
	}
	manifestInner := updated[manifestIdx[2]:manifestIdx[3]]

	itemRe := regexp.MustCompile(`(?is)<(?:[a-zA-Z_][\w.-]*:)?item\b[^>]*?/?>`)
	kept := itemRe.ReplaceAllFunc(manifestInner, func(tag []byte) []byte {
		attrs := string(tag)
		id := strings.ToLower(strings.TrimSpace(extractAttrValue(attrs, "id")))
		href := strings.TrimSpace(extractAttrValue(attrs, "href"))
		properties := strings.ToLower(strings.TrimSpace(extractAttrValue(attrs, "properties")))
		if id == "cover-image" || strings.Contains(properties, "cover-image") || isPreferredCoverFilename(href) {
			return []byte("")
		}
		return tag
	})

	escapedHref, _ := xmlEscape(canonicalHref)
	coverItem := []byte(`` + "\n" + `<item id="cover-image" href="` + escapedHref + `" media-type="image/jpeg" properties="cover-image"/>`)
	newManifestInner := append(kept, coverItem...)

	rebuilt := make([]byte, 0, len(updated)-len(manifestInner)+len(newManifestInner))
	rebuilt = append(rebuilt, updated[:manifestIdx[2]]...)
	rebuilt = append(rebuilt, newManifestInner...)
	rebuilt = append(rebuilt, updated[manifestIdx[3]:]...)

	return rebuilt, nil
}

func encodeImageForMediaType(img image.Image, mediaType, targetPath string) ([]byte, error) {
	mt := strings.ToLower(strings.TrimSpace(mediaType))
	if mt == "" {
		mt = mediaTypeFromPath(targetPath)
	}
	var out bytes.Buffer
	switch mt {
	case "image/png":
		if err := png.Encode(&out, img); err != nil {
			return nil, err
		}
	default:
		if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: 90}); err != nil {
			return nil, err
		}
	}
	return out.Bytes(), nil
}

func mediaTypeFromPath(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".png":
		return "image/png"
	default:
		return "image/jpeg"
	}
}

func isPreferredCoverFilename(path string) bool {
	base := strings.ToLower(strings.TrimSpace(filepath.Base(path)))
	return base == "cover.jpg" || base == "cover.jpeg" || base == "cover.png"
}

func readZipEntry(files []*zip.File, path string) ([]byte, error) {
	target := normalizeZipPath(path)
	for _, f := range files {
		if normalizeZipPath(f.Name) != target {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		b, err := io.ReadAll(rc)
		if err != nil {
			return nil, err
		}
		return b, nil
	}
	return nil, os.ErrNotExist
}

func normalizeZipPath(path string) string {
	p := strings.ReplaceAll(path, "\\", "/")
	p = strings.TrimSpace(p)
	p = strings.TrimPrefix(p, "./")
	p = filepath.ToSlash(filepath.Clean(p))
	p = strings.TrimPrefix(p, "/")
	if p == "." {
		return ""
	}
	return p
}

func saveExternalCover(srcPath string, bookID int) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()

	os.MkdirAll("./data/covers", 0755)
	dstPath := fmt.Sprintf("./data/covers/%d.jpg", bookID)
	dst, err := os.Create(dstPath)
	if err != nil {
		return err
	}
	defer dst.Close()

	_, err = io.Copy(dst, src)
	return err
}

func extractZipFile(f *zip.File, bookID int) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()

	os.MkdirAll("./data/covers", 0755)
	out, err := os.Create(fmt.Sprintf("./data/covers/%d.jpg", bookID))
	if err != nil {
		return err
	}
	defer out.Close()

	_, err = io.Copy(out, rc)
	return err
}

// coverCachePath returns the cached cover location for a book id.
func coverCachePath(bookID int) string {
	return fmt.Sprintf("./data/covers/%d.jpg", bookID)
}

// identifierFromOPF pulls an ISBN-ish identifier out of parsed OPF metadata.
// Most EPUBs carry it in <dc:identifier> rather than a <meta> tag, and many
// store a UUID there instead, so prefer a value that actually looks like an
// ISBN and fall back to any <meta> ISBN.
func identifierFromOPF(opf *OPF) string {
	if opf == nil {
		return ""
	}
	for _, id := range opf.Identifiers {
		if isbn := ISBNFromString(id); isbn != "" {
			return isbn
		}
	}
	for _, m := range opf.Meta {
		if strings.Contains(strings.ToLower(m.Name), "isbn") {
			if isbn := ISBNFromString(m.Content); isbn != "" {
				return isbn
			}
		}
	}
	return ""
}

var isbnDigitsRe = regexp.MustCompile(`\d[\d-]{8,}[\dXx]`)

// ISBNFromString extracts a 10- or 13-digit ISBN from a raw identifier value,
// rejecting UUIDs and other non-ISBN identifiers.
func ISBNFromString(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	// UUID-shaped identifiers are common in Calibre exports; never an ISBN.
	if strings.Count(raw, "-") == 4 && len(raw) >= 32 {
		return ""
	}
	m := isbnDigitsRe.FindString(raw)
	if m == "" {
		return ""
	}
	clean := strings.Map(func(r rune) rune {
		if (r >= '0' && r <= '9') || r == 'X' || r == 'x' {
			return r
		}
		return -1
	}, m)
	clean = strings.ToUpper(clean)
	if len(clean) == 10 || len(clean) == 13 {
		return clean
	}
	return ""
}

// bestCoverInEPUB scans every image in the archive and returns the one that
// best matches book-cover shape and size, along with its score. Returns nil
// when the EPUB contains no usable artwork.
func bestCoverInEPUB(files []*zip.File) (*zip.File, int) {
	var best *zip.File
	bestScore := 0

	for _, f := range files {
		low := strings.ToLower(f.Name)
		if !strings.HasSuffix(low, ".jpg") && !strings.HasSuffix(low, ".jpeg") &&
			!strings.HasSuffix(low, ".png") {
			continue
		}
		// Skip obviously huge entries; decoding config is cheap but opening
		// every asset in a large EPUB is not free.
		if f.UncompressedSize64 > 25<<20 {
			continue
		}

		rc, err := f.Open()
		if err != nil {
			continue
		}
		cfg, _, err := image.DecodeConfig(rc)
		rc.Close()
		if err != nil {
			continue
		}

		score := normalize.CoverScore(f.Name, cfg.Width, cfg.Height)
		if score > bestScore {
			bestScore = score
			best = f
		}
	}
	return best, bestScore
}

// canonicalSubcategory picks a readable secondary label for a book whose
// category has been mapped to a canonical genre. It returns "" when no subject
// adds information beyond the genre itself.
func canonicalSubcategory(subjects []string, genre string) string {
	lowerGenre := strings.ToLower(genre)
	for _, s := range subjects {
		t := strings.TrimSpace(s)
		if t == "" || len(t) > 40 {
			continue
		}
		lt := strings.ToLower(t)
		if lt == lowerGenre {
			continue
		}
		// Skip keyword dumps and values that carry no genre meaning.
		if strings.ContainsAny(t, ";|") || normalize.CanonicalGenre(t) == "" {
			continue
		}
		if normalize.CanonicalGenre(t) == genre && !strings.EqualFold(t, genre) {
			return t
		}
	}
	return ""
}

// metaContentByName reads a <meta name="..." content="..."> value from parsed
// OPF metadata.
func metaContentByName(opf *OPF, name string) string {
	if opf == nil {
		return ""
	}
	for _, m := range opf.Meta {
		if strings.EqualFold(strings.TrimSpace(m.Name), name) {
			return strings.TrimSpace(m.Content)
		}
	}
	return ""
}

// ScoreBook rates a book's metadata completeness using its current database
// row and cached cover. Both the scanner and the on-demand rescore endpoint
// call this, so a book scored during a scan and a book rescored after manual
// edits are judged by exactly the same rules.
func ScoreBook(book database.Book, bookID int, identifier, series, seriesIndex,
	authorFlag, titleFlag string) normalize.QualityResult {
	cw, ch := normalize.CoverDimensions(coverCachePath(bookID))
	return normalize.Score(normalize.QualityInput{
		Title:       book.Title,
		Author:      book.Author,
		Description: book.Description,
		Category:    book.Category,
		Identifier:  identifier,
		Series:      series,
		SeriesIndex: seriesIndex,
		CoverName:   "cover.jpg",
		CoverWidth:  cw,
		CoverHeight: ch,
		AuthorFlag:  authorFlag,
		TitleFlag:   titleFlag,
	})
}

// RescoreBook re-reads a book's live EPUB metadata and cached cover and
// returns a fresh quality result. Used after manual edits or an applied
// cover change, where the database row alone does not reflect everything
// that was written to the file.
func RescoreBook(book database.Book, epubPath string) normalize.QualityResult {
	identifier := ""
	series := ""
	seriesIndex := ""
	authorFlag := ""
	titleFlag := ""

	if live, err := ExtractLiveMetadata(epubPath); err == nil && live != nil {
		identifier = ISBNFromString(live.Identifier)
		series = live.Series
		seriesIndex = live.SeriesIndex
		// Re-run the deterministic checks so a book whose author was fixed by
		// hand stops carrying its old ambiguity flag.
		authorFlag = normalize.Author(book.Author).Flag
		titleRes := normalize.Title(book.Title, series, seriesIndex)
		titleFlag = titleRes.Flag
		series = titleRes.Series
		seriesIndex = titleRes.SeriesIndex
	}

	return ScoreBook(book, book.ID, identifier, series, seriesIndex, authorFlag, titleFlag)
}

// authorFromLibraryPath returns the author implied by the library layout,
// which is <Author>/<Title>/book.epub. It is the library's own organizing
// decision, so it beats parsing a filename.
//
// An empty string means the file does not sit under an author directory -- it
// is loose in the library root, or the path could not be made relative.
func authorFromLibraryPath(root, bookPath string) string {
	rel, err := filepath.Rel(root, bookPath)
	if err != nil {
		return ""
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) < 2 {
		return "" // directly in the root: no author folder to read
	}
	return strings.TrimSpace(parts[0])
}

// opfIntegrity captures the structural facts about an OPF that a rewrite must
// not degrade. It is deliberately a "no worse than before" model rather than a
// validity model: plenty of real books arrive already broken -- a <package
// unique-identifier> pointing at an id that never existed, refines with no
// target -- and refusing to write those would block legitimate edits. What we
// refuse is making a file worse than we found it.
type opfIntegrity struct {
	metadataClosed  bool
	uniqueID        string
	uniqueIDRsolves bool
	liveRefines     map[string]struct{}
	counts          map[string]int
	attributed      map[string]int
}

// integrityTags are the elements whose loss actually costs the reader
// something: contributors, identifiers and titles.
var integrityTags = []string{"title", "creator", "identifier"}

var (
	opfPackageRe     = regexp.MustCompile(`(?is)<package\b[^>]*>`)
	opfUniqueIDRe    = regexp.MustCompile(`(?i)unique-identifier="([^"]+)"`)
	opfRefinesRe     = regexp.MustCompile(`(?i)refines="#([^"]+)"`)
	opfAnyIDRe       = regexp.MustCompile(`(?i)<[^>]*\bid="([^"]+)"`)
	opfMetaCloseRe   = regexp.MustCompile(`(?i)</metadata>`)
	opfAttributedEls = regexp.MustCompile(`(?i)^<[^>]*\s(?:opf:)?(?:scheme|role|file-as|id)=`)
)

func summariseOPF(doc []byte) opfIntegrity {
	s := opfIntegrity{
		metadataClosed: opfMetaCloseRe.Match(doc),
		liveRefines:    map[string]struct{}{},
		counts:         map[string]int{},
		attributed:     map[string]int{},
	}

	ids := map[string]struct{}{}
	for _, m := range opfAnyIDRe.FindAllSubmatch(doc, -1) {
		ids[string(m[1])] = struct{}{}
	}

	if pkg := opfPackageRe.Find(doc); pkg != nil {
		if m := opfUniqueIDRe.FindSubmatch(pkg); m != nil {
			s.uniqueID = string(m[1])
			// The reference must point at a dc:identifier specifically; an
			// unrelated element carrying the same id does not make the package
			// valid.
			idRe := regexp.MustCompile(`(?is)<(?:dc:)?identifier[^>]*\bid="` + regexp.QuoteMeta(s.uniqueID) + `"`)
			s.uniqueIDRsolves = idRe.Match(doc)
		}
	}

	// Only refines that resolved are recorded: one that already dangled is
	// pre-existing damage, not ours to answer for.
	for _, m := range opfRefinesRe.FindAllSubmatch(doc, -1) {
		ref := string(m[1])
		if _, ok := ids[ref]; ok {
			s.liveRefines[ref] = struct{}{}
		}
	}

	for _, tag := range integrityTags {
		re := regexp.MustCompile(fmt.Sprintf(`(?is)<(?:dc:)?%s\b[^>]*>.*?</(?:dc:)?%s>`,
			regexp.QuoteMeta(tag), regexp.QuoteMeta(tag)))
		for _, el := range re.FindAll(doc, -1) {
			s.counts[tag]++
			if opfAttributedEls.Match(el) {
				s.attributed[tag]++
			}
		}
	}
	return s
}

// regressionAgainst reports what the rewrite destroyed, or nil if the document
// is no worse than before.
func (after opfIntegrity) regressionAgainst(before opfIntegrity) error {
	if before.metadataClosed && !after.metadataClosed {
		return fmt.Errorf("</metadata> was lost: the OPF is truncated")
	}
	if before.uniqueIDRsolves && !after.uniqueIDRsolves {
		return fmt.Errorf("package unique-identifier %q no longer resolves to a dc:identifier", before.uniqueID)
	}
	var broken []string
	for ref := range before.liveRefines {
		if _, ok := after.liveRefines[ref]; !ok {
			broken = append(broken, ref)
		}
	}
	if len(broken) > 0 {
		sort.Strings(broken)
		return fmt.Errorf("meta refines no longer resolve: %s", strings.Join(broken, ", "))
	}
	for _, tag := range integrityTags {
		if after.counts[tag] < before.counts[tag] {
			return fmt.Errorf("dc:%s count dropped from %d to %d", tag, before.counts[tag], after.counts[tag])
		}
		if after.attributed[tag] < before.attributed[tag] {
			return fmt.Errorf("dc:%s elements carrying attributes dropped from %d to %d (opf:scheme, opf:role, file-as or id was stripped)",
				tag, before.attributed[tag], after.attributed[tag])
		}
	}
	return nil
}

// readOPFFromEPUB pulls the package document out of an EPUB on disk.
func readOPFFromEPUB(epubPath string) ([]byte, error) {
	reader, err := zip.OpenReader(epubPath)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	opfPath, err := findOPFPath(reader.File)
	if err != nil {
		return nil, err
	}
	if opfPath == "" {
		return nil, fmt.Errorf("opf package document not found")
	}
	for _, f := range reader.File {
		if f.Name == opfPath {
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			defer rc.Close()
			return io.ReadAll(rc)
		}
	}
	return nil, fmt.Errorf("opf package document %q missing from archive", opfPath)
}

// assertNoRewriteRegression compares the rewritten EPUB against the original
// it is about to replace and refuses the swap if metadata was destroyed.
//
// This exists because a writer bug is silent by nature: the rewrite succeeds,
// the file is valid zip, and the loss only surfaces later when something tries
// to read an identifier scheme or follow a refines reference. A release of this
// server stripped opf:scheme and dc:title ids from 446 books in a real library
// before anyone noticed. The cost of this check is one extra OPF parse per
// write; the cost of not having it was a day of repair work.
func assertNoRewriteRegression(originalPath, rewrittenPath string) error {
	beforeDoc, err := readOPFFromEPUB(originalPath)
	if err != nil {
		// An unreadable original means there is no baseline to protect, and
		// refusing the write would strand the file forever.
		return nil
	}
	afterDoc, err := readOPFFromEPUB(rewrittenPath)
	if err != nil {
		return fmt.Errorf("rewritten EPUB is unreadable, refusing to replace the original: %w", err)
	}
	if err := summariseOPF(afterDoc).regressionAgainst(summariseOPF(beforeDoc)); err != nil {
		return fmt.Errorf("refusing to write %s: %w", filepath.Base(originalPath), err)
	}
	return nil
}

// scanStats accumulates what an indexing pass did.
type scanStats struct {
	Total      int
	Rescanned  int
	NoMeta     int
	NoCover    int
	Normalized int
	Flagged    int
	QualitySum int
	Relinked   int
}

// indexBookTx derives and stores one book's row from the EPUB at path.
//
// It is shared by the library walk and the targeted single-path index so that
// both produce byte-identical rows; a second copy of this logic would drift
// from the one that scans the library, and the drift would be invisible until
// a book indexed by one route disagreed with the same book indexed by the
// other.
//
// force skips the modification-time check, which is what a caller that already
// knows the file changed -- an importer webhook, say -- needs: a rename leaves
// the mtime untouched, so the incremental check would decide there is nothing
// to do.
func (s *Scanner) indexBookTx(tx *sql.Tx, realPath, path string, info fs.FileInfo, categorySource string, stats *scanStats, force bool) error {
	if info == nil {
		return fmt.Errorf("no file info for %s", path)
	}
	stats.Total++
	relPath, _ := database.RelativeLibraryPath(realPath, path)

	if !force && !s.db.NeedsReScan(path, info.ModTime()) {
		return nil
	}
	// A path we have never seen may be a known book whose library is now
	// mounted elsewhere; reclaim its row rather than starting a new one.
	if moved, err := s.db.RelinkMovedBookTx(tx, relPath, path); err != nil {
		log.Printf("❌ Error relinking %s: %v", path, err)
	} else if moved {
		stats.Relinked++
	}
	stats.Rescanned++

	meta, err := ExtractMetadata(path)
	if err != nil || meta == nil || meta.Title == "" {
		stats.NoMeta++
		log.Printf("⚠  Metadata missing for %s, using filename.", filepath.Base(path))
		// The library is laid out <Author>/<Title>/book.epub, so the
		// folder names the author more reliably than parsing the filename
		// does -- and far more usefully than "Unknown Author", which also
		// left the author's name stranded in the title.
		creator := authorFromLibraryPath(realPath, path)
		if creator == "" {
			creator = "Unknown Author"
		}
		meta = &OPF{
			Title:   strings.TrimSuffix(filepath.Base(path), filepath.Ext(filepath.Base(path))),
			Creator: creator,
		}
	}

	// Tier 1: deterministic, offline normalization. Pure string rules --
	// no network, no guessing. Anything ambiguous is flagged for review
	// rather than rewritten.
	authorRes := normalize.Author(meta.Creator)
	// The author's own name inside its title is a filename convention that
	// leaked into metadata. It comes off before series parsing, because a
	// leading author blocks the series prefix from matching at all:
	// "Jonathan Kellerman - [Alex Delaware 01] - When the Bough Breaks"
	// yields no series until the author is out of the way.
	rawTitle := normalize.StripAuthorFromTitle(meta.Title, authorRes.Value)
	// Calibre and friends record the series in <meta name="calibre:series">.
	// Prefer that over anything parsed out of the title.
	titleRes := normalize.Title(rawTitle,
		metaContentByName(meta, "calibre:series"),
		metaContentByName(meta, "calibre:series_index"))
	if rawTitle != meta.Title {
		titleRes.Changed = true
	}
	if authorRes.Changed || titleRes.Changed {
		stats.Normalized++
	}

	book := database.Book{
		Path:        path,
		Title:       titleRes.Title,
		Author:      authorRes.Value,
		Description: meta.Description,
		Series:      titleRes.Series,
		SeriesIndex: titleRes.SeriesIndex,
		ModTime:     info.ModTime(),
		RelPath:     relPath,
	}
	book.Category, book.Subcategory = categoriesFor(categorySource, realPath, path, meta.Subjects)

	id, err := s.db.SaveBookTx(tx, book)
	if err != nil {
		log.Printf("❌ Error saving book to DB: %v", err)
		return nil
	}

	if err := SaveCover(path, int(id)); err != nil {
		stats.NoCover++
	}

	q := ScoreBook(book, int(id), identifierFromOPF(meta),
		titleRes.Series, titleRes.SeriesIndex, authorRes.Flag, titleRes.Flag)
	stats.QualitySum += q.Score
	flags := normalize.FlagsString(q.Flags)
	if flags != "" {
		stats.Flagged++
	}
	if err := s.db.SaveEnrichmentTx(tx, database.Enrichment{
		BookID:      int(id),
		Quality:     q.Score,
		ReviewFlags: flags,
		MetaSource:  "epub",
		CoverSource: "epub",
		LastChecked: time.Now().UTC(),
	}); err != nil {
		log.Printf("⚠  Error saving enrichment for book %d: %v", id, err)
	}

	return nil
}

// Actions reported by IndexPaths.
const (
	ActionIndexed   = "indexed"
	ActionUnchanged = "unchanged"
	ActionRemoved   = "removed"
	ActionRelinked  = "relinked"
	ActionNotFound  = "not_found"
	ActionError     = "error"
)

// IndexOutcome reports what happened to one requested path.
type IndexOutcome struct {
	Path     string `json:"path"`
	Resolved string `json:"resolved,omitempty"`
	Action   string `json:"action"`
	BookID   int    `json:"book_id,omitempty"`
	Error    string `json:"error,omitempty"`
}

// MaxIndexPaths bounds a single targeted request. A webhook that has gone wrong
// should be rejected, not allowed to drive the whole catalogue one path at a
// time.
const MaxIndexPaths = 500

// IndexPaths indexes specific books instead of walking the library.
//
// Order matters and is deliberate. Present files are indexed FIRST, then
// missing ones are removed. A rename arrives as a delete of the old path plus
// an import of the new one, and the two can land in either order or in the same
// request: indexing first lets the relink-by-relative-path logic reclaim the
// existing row, so the book keeps its id. Removing first would strand that row,
// the book would be re-added under a fresh id, and everything keyed to the old
// id -- review state, locks, download links -- would be silently cut loose.
//
// Paths may come from another application with a different mount point, so each
// one is resolved against this library: on disk for files that exist, and
// against the stored relative path for files that do not.
func (s *Scanner) IndexPaths(root string, paths []string, force bool) ([]IndexOutcome, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	if len(paths) > MaxIndexPaths {
		return nil, fmt.Errorf("%d paths requested, limit is %d", len(paths), MaxIndexPaths)
	}
	realPath, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	categorySource := resolveCategorySource()

	type pending struct {
		requested string
		resolved  string
		info      fs.FileInfo
	}
	var present []pending
	var absent []string
	seen := map[string]struct{}{}
	for _, raw := range paths {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if _, dup := seen[raw]; dup {
			continue
		}
		seen[raw] = struct{}{}
		if resolved, info, ok := resolveExistingUnderRoot(realPath, raw); ok {
			present = append(present, pending{requested: raw, resolved: resolved, info: info})
			continue
		}
		absent = append(absent, raw)
	}

	outcomes := make([]IndexOutcome, 0, len(present)+len(absent))

	// Resolve the vanished paths FIRST, but only to identify their rows -- not
	// to delete them. A rename arrives as a delete of the old path plus an
	// import of the new one, and the row behind the old path is the one the new
	// file should inherit.
	type missingRow struct {
		requested  string
		id         int
		storedPath string
		consumed   bool
	}
	var missing []*missingRow
	for _, raw := range absent {
		id, storedPath, found, err := s.findByAnySuffix(realPath, raw)
		switch {
		case err != nil:
			outcomes = append(outcomes, IndexOutcome{Path: raw, Action: ActionError, Error: err.Error()})
		case !found:
			outcomes = append(outcomes, IndexOutcome{Path: raw, Action: ActionNotFound})
		default:
			// A row whose file is in fact still there means the path we were
			// handed simply did not resolve. Never read that as a deletion.
			if _, statErr := os.Stat(storedPath); statErr == nil {
				outcomes = append(outcomes, IndexOutcome{
					Path: raw, Resolved: storedPath, Action: ActionUnchanged, BookID: id,
				})
				continue
			}
			missing = append(missing, &missingRow{requested: raw, id: id, storedPath: storedPath})
		}
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	stats := scanStats{}

	for _, p := range present {
		relPath, _ := database.RelativeLibraryPath(realPath, p.resolved)

		// If nothing is stored under this relative path, the file may be a
		// rename of one we were just told vanished. Pair them by folder: an
		// importer renames a book inside its own directory, and matching on the
		// directory keeps the pairing from reaching across authors.
		if relPath != "" {
			if _, exists, err := s.db.BookIDByRelPathTx(tx, relPath); err == nil && !exists {
				for _, m := range missing {
					if m.consumed || filepath.Dir(m.storedPath) != filepath.Dir(p.resolved) {
						continue
					}
					if err := s.db.RelinkRenamedBookTx(tx, m.id, p.resolved, relPath); err != nil {
						log.Printf("❌ Error relinking renamed book %d: %v", m.id, err)
						break
					}
					m.consumed = true
					stats.Relinked++
					outcomes = append(outcomes, IndexOutcome{
						Path: m.requested, Resolved: p.resolved, Action: ActionRelinked, BookID: m.id,
					})
					break
				}
			}
		}

		before := stats.Rescanned
		if err := s.indexBookTx(tx, realPath, p.resolved, p.info, categorySource, &stats, force); err != nil {
			outcomes = append(outcomes, IndexOutcome{
				Path: p.requested, Resolved: p.resolved, Action: ActionError, Error: err.Error(),
			})
			continue
		}
		action := ActionUnchanged
		if stats.Rescanned > before {
			action = ActionIndexed
		}
		id, _, _ := s.db.BookIDByRelPathTx(tx, relPath)
		outcomes = append(outcomes, IndexOutcome{
			Path: p.requested, Resolved: p.resolved, Action: action, BookID: id,
		})
	}

	// Anything still missing was a real deletion, not half of a rename.
	for _, m := range missing {
		if m.consumed {
			continue
		}
		if err := s.db.DeleteBookTx(tx, m.id); err != nil {
			outcomes = append(outcomes, IndexOutcome{Path: m.requested, Action: ActionError, Error: err.Error()})
			continue
		}
		outcomes = append(outcomes, IndexOutcome{
			Path: m.requested, Resolved: m.storedPath, Action: ActionRemoved, BookID: m.id,
		})
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	return outcomes, nil
}

// findByAnySuffix looks a book up by the longest trailing part of an outside
// path that matches a stored relative path.
func (s *Scanner) findByAnySuffix(realPath, outside string) (int, string, bool, error) {
	for _, cand := range pathSuffixes(outside) {
		id, stored, found, err := s.db.FindBookByRelPath(cand)
		if err != nil {
			return 0, "", false, err
		}
		if found {
			return id, stored, true, nil
		}
	}
	return 0, "", false, nil
}

// resolveExistingUnderRoot maps a path from another application onto a real
// file in this library.
//
// Importers report paths through their own mount point -- /ebooks/... where
// this server sees /app/books/... -- so the prefix cannot be compared. Rather
// than requiring the operator to configure the mapping (and to keep it correct
// forever), the path's trailing components are tried against the library from
// longest to shortest and the first file that exists wins. Longest-first means
// the most specific match is taken, so the result does not depend on how deep
// the two mount points happen to differ.
func resolveExistingUnderRoot(root, outside string) (string, fs.FileInfo, bool) {
	// Already one of ours.
	if under, ok := pathIsUnder(root, outside); ok {
		if info, err := os.Stat(under); err == nil && !info.IsDir() {
			return under, info, true
		}
	}
	for _, cand := range pathSuffixes(outside) {
		full := filepath.Join(root, cand)
		if under, ok := pathIsUnder(root, full); ok {
			if info, err := os.Stat(under); err == nil && !info.IsDir() {
				return under, info, true
			}
		}
	}
	return "", nil, false
}

// pathIsUnder cleans a path and confirms it stays inside root, so a caller
// cannot reach outside the library with "..".
func pathIsUnder(root, p string) (string, bool) {
	root = filepath.Clean(root)
	abs := p
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(root, abs)
	}
	abs = filepath.Clean(abs)
	if abs == root {
		return abs, false
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return abs, true
}

// pathSuffixes returns the trailing component runs of a path, longest first:
// "/ebooks/A/B/c.epub" yields "ebooks/A/B/c.epub", "A/B/c.epub", "B/c.epub",
// "c.epub".
func pathSuffixes(p string) []string {
	p = filepath.ToSlash(strings.TrimSpace(p))
	parts := []string{}
	for _, seg := range strings.Split(p, "/") {
		if seg != "" && seg != "." {
			parts = append(parts, seg)
		}
	}
	out := make([]string, 0, len(parts))
	for i := range parts {
		out = append(out, filepath.Join(parts[i:]...))
	}
	return out
}
