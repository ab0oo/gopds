// SPDX-License-Identifier: MIT

package scanner

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// ErrNoReplaceableCover means the EPUB declares no cover image that can be
// overwritten in place: none at all, one that is not a JPEG or PNG, or one
// whose manifest entry points at a file the archive does not contain.
var ErrNoReplaceableCover = errors.New("no cover image to replace in place")

// ReplaceCoverImageInPlace overwrites the bytes of an EPUB's declared cover
// image, keeping its path, manifest entry and format, and returns the zip path
// it replaced.
//
// Earlier releases instead normalised a book onto a new cover.jpg: they
// deleted the old image, renamed the manifest item and added an EPUB 3
// properties attribute. A cover page still pointing at the old image then
// showed a missing file, and an EPUB 2 package gained an attribute it does
// not allow (RepairEPUB undoes both). Here nothing but the image's bytes
// changes: the OPF and every other
// entry are copied verbatim, so no reference anywhere in the book can break.
func ReplaceCoverImageInPlace(epubPath string, imageBytes []byte) (string, error) {
	reader, err := zip.OpenReader(epubPath)
	if err != nil {
		return "", err
	}
	defer reader.Close()

	opfPath, err := findOPFPath(reader.File)
	if err != nil {
		return "", err
	}
	if opfPath == "" {
		return "", fmt.Errorf("opf package document not found")
	}
	opfContent, err := readZipEntry(reader.File, opfPath)
	if err != nil {
		return "", err
	}
	var opf OPF
	if err := xml.Unmarshal(opfContent, &opf); err != nil {
		return "", err
	}

	target, mediaType := declaredCoverImage(opf, filepath.Dir(opfPath))
	if target == "" {
		return "", ErrNoReplaceableCover
	}
	var entry *zip.File
	for _, f := range reader.File {
		if normalizeZipPath(f.Name) == target {
			entry = f
			break
		}
	}
	if entry == nil {
		return "", ErrNoReplaceableCover
	}

	img, _, err := image.Decode(bytes.NewReader(imageBytes))
	if err != nil {
		return "", fmt.Errorf("decoding new cover: %w", err)
	}
	encoded, err := encodeImageForMediaType(img, mediaType, target)
	if err != nil {
		return "", err
	}

	tempFile, err := os.CreateTemp(filepath.Dir(epubPath), ".gopds-*.epub")
	if err != nil {
		return "", err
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
	for _, f := range reader.File {
		if f != entry {
			if err := copyEntryVerbatim(writer, f); err != nil {
				_ = writer.Close()
				return "", err
			}
			continue
		}
		h := reusedHeader(f)
		dst, err := writer.CreateHeader(&h)
		if err != nil {
			_ = writer.Close()
			return "", err
		}
		if _, err := dst.Write(encoded); err != nil {
			_ = writer.Close()
			return "", err
		}
	}
	if err := writer.Close(); err != nil {
		return "", err
	}
	if err := tempFile.Close(); err != nil {
		return "", err
	}

	// Replacing a cover in place rewrites one image entry and nothing else --
	// not even the package document, since the href does not move.
	if err := assertNoRewriteRegression(epubPath, tempPath, WriteIntent{
		Entries: baseNames(entry.Name),
		Reason:  "cover replaced in place",
	}); err != nil {
		return "", err
	}
	if err := preserveFileMode(epubPath, tempPath); err != nil {
		return "", err
	}
	if err := os.Rename(tempPath, epubPath); err != nil {
		return "", err
	}
	keep = true
	return target, nil
}

// declaredCoverImage finds the cover image the package itself declares -- the
// EPUB 3 cover-image property, then the EPUB 2 <meta name="cover"> -- and
// returns its zip path and media type. Only JPEG and PNG qualify, since those
// are what can be re-encoded in kind. Filename guesses are deliberately not
// used: overwriting an image the book never called its cover is how an
// illustration gets replaced.
func declaredCoverImage(opf OPF, opfDir string) (string, string) {
	pick := func(href, mediaType string) (string, string) {
		mt := strings.ToLower(strings.TrimSpace(mediaType))
		if mt == "image/jpg" {
			mt = "image/jpeg"
		}
		if mt != "image/jpeg" && mt != "image/png" {
			return "", ""
		}
		if u, err := url.PathUnescape(href); err == nil {
			href = u
		}
		return normalizeZipPath(filepath.Join(opfDir, href)), mt
	}

	for _, item := range opf.Manifest {
		for _, p := range strings.Fields(item.Properties) {
			if strings.EqualFold(p, "cover-image") {
				return pick(item.Href, item.MediaType)
			}
		}
	}

	coverID := ""
	for _, m := range opf.Meta {
		if strings.EqualFold(strings.TrimSpace(m.Name), "cover") {
			coverID = strings.TrimSpace(m.Content)
			break
		}
	}
	if coverID != "" {
		for _, item := range opf.Manifest {
			if strings.TrimSpace(item.ID) == coverID {
				return pick(item.Href, item.MediaType)
			}
		}
	}
	return "", ""
}

var (
	closingManifest = regexp.MustCompile(`(?i)</((?:[A-Za-z_][\w.-]*:)?)manifest\s*>`)
	closingMetadata = regexp.MustCompile(`(?i)</((?:[A-Za-z_][\w.-]*:)?)metadata\s*>`)
)

// AddCoverImage gives a book that declares no cover one, by insertion only:
// a new JPEG at an unused path, one manifest item, and a <meta name="cover">
// naming it (plus the cover-image property on an EPUB 3 package). Every
// existing entry, and every existing line of the package document, is kept.
//
// A book that already declares a cover is refused: a second declaration
// would conflict with the first, and that first one is what
// ReplaceCoverImageInPlace could not overwrite (a GIF or SVG, or a file the
// archive lacks), so it is left for a person to sort out.
func AddCoverImage(epubPath string, imageBytes []byte) error {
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
	opfRaw, err := readZipEntry(reader.File, opfPath)
	if err != nil {
		return err
	}
	var pkg repairPackage
	if err := xml.Unmarshal(opfRaw, &pkg); err != nil {
		return err
	}
	for _, m := range pkg.Metadata {
		if strings.EqualFold(strings.TrimSpace(m.Name), "cover") {
			return fmt.Errorf("%w: the book's declared cover is not a JPEG or PNG it contains, so it is left as it is", ErrNoReplaceableCover)
		}
	}
	for _, it := range pkg.Manifest {
		for _, p := range strings.Fields(it.Properties) {
			if strings.EqualFold(p, "cover-image") {
				return fmt.Errorf("%w: the book's declared cover is not a JPEG or PNG it contains, so it is left as it is", ErrNoReplaceableCover)
			}
		}
	}

	encoded, err := ConvertImageToJPEG(imageBytes)
	if err != nil {
		return fmt.Errorf("decoding new cover: %w", err)
	}

	opfDir := path.Dir(opfPath)
	taken := map[string]bool{}
	for _, f := range reader.File {
		taken[f.Name] = true
	}
	ids := map[string]bool{}
	for _, it := range pkg.Manifest {
		ids[it.ID] = true
	}
	href, id := "gopds-cover.jpg", "gopds-cover"
	for i := 1; taken[path.Join(opfDir, href)]; i++ {
		href = fmt.Sprintf("gopds-cover-%d.jpg", i)
	}
	for i := 1; ids[id]; i++ {
		id = fmt.Sprintf("gopds-cover-%d", i)
	}
	entryName := path.Join(opfDir, href)
	if opfDir == "." {
		entryName = href
	}

	opf := string(opfRaw)
	man := closingManifest.FindAllStringSubmatchIndex(opf, -1)
	meta := closingMetadata.FindAllStringSubmatchIndex(opf, -1)
	if len(man) != 1 || len(meta) != 1 {
		return fmt.Errorf("package document has no single <manifest> and <metadata> to add a cover to")
	}
	props := ""
	if strings.HasPrefix(strings.TrimSpace(pkg.Version), "3") {
		props = ` properties="cover-image"`
	}
	manPrefix := opf[man[0][2]:man[0][3]]
	metaPrefix := opf[meta[0][2]:meta[0][3]]
	item := fmt.Sprintf(`<%sitem id="%s" href="%s" media-type="image/jpeg"%s/>`+"\n", manPrefix, id, href, props)
	metaTag := fmt.Sprintf(`<%smeta name="cover" content="%s"/>`+"\n", metaPrefix, id)
	// Insert the later one first so the earlier offset stays valid.
	if man[0][0] > meta[0][0] {
		opf = opf[:man[0][0]] + item + opf[man[0][0]:]
		opf = opf[:meta[0][0]] + metaTag + opf[meta[0][0]:]
	} else {
		opf = opf[:meta[0][0]] + metaTag + opf[meta[0][0]:]
		opf = opf[:man[0][0]] + item + opf[man[0][0]:]
	}

	tempFile, err := os.CreateTemp(filepath.Dir(epubPath), ".gopds-*.epub")
	if err != nil {
		return err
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
	for _, f := range reader.File {
		var werr error
		if f.Name == opfPath {
			h := reusedHeader(f)
			var dst io.Writer
			if dst, werr = writer.CreateHeader(&h); werr == nil {
				_, werr = dst.Write([]byte(opf))
			}
		} else {
			werr = copyEntryVerbatim(writer, f)
		}
		if werr != nil {
			_ = writer.Close()
			return werr
		}
	}
	dst, err := writer.CreateHeader(&zip.FileHeader{Name: entryName, Method: zip.Store})
	if err == nil {
		_, err = dst.Write(encoded)
	}
	if err != nil {
		_ = writer.Close()
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	if err := tempFile.Close(); err != nil {
		return err
	}
	// Adding a cover writes the new image entry and the package document that
	// has to declare it.
	if err := assertNoRewriteRegression(epubPath, tempPath, WriteIntent{
		Entries: baseNames(opfPath, entryName),
		Reason:  "cover added",
	}); err != nil {
		return err
	}
	if err := preserveFileMode(epubPath, tempPath); err != nil {
		return err
	}
	if err := os.Rename(tempPath, epubPath); err != nil {
		return err
	}
	keep = true
	return nil
}
