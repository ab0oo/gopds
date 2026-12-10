// SPDX-License-Identifier: MIT

package scanner

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	"net/url"
	"os"
	"path/filepath"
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
// This is the unattended counterpart to WriteCoverBytesToEPUB, which
// normalises a book onto a new cover.jpg: it deletes the old image, renames
// the manifest item and adds an EPUB 3 properties attribute. A cover page
// still pointing at the old image then shows a missing file, and an EPUB 2
// package gains an attribute it does not allow -- both seen on real library
// books. Here nothing but the image's bytes changes: the OPF and every other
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

	if err := assertNoRewriteRegression(epubPath, tempPath); err != nil {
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
