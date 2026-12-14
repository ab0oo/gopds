/* SPDX-License-Identifier: MIT */

package scanner

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"image"
	"os"
	"path/filepath"
	"strings"

	"github.com/ab0oo/gopds/internal/normalize"
)

// Choosing which image in an EPUB is the cover.
//
// This used to be decided by geometry alone: every image scored on pixel count
// discounted by how far its aspect ratio sat from 0.667, highest score wins.
// The package document's own declaration was consulted only if that scoring
// found nothing at all, which is backwards -- a lucky aspect ratio outranked
// the book telling us which image is the cover.
//
// It picked the title page for Catherine Coulter's Insidious, where the real
// cover (1325x2000), the back matter (1353x2000) and the title page
// (1334x2000) are nearly identical in shape and size. The title page won by
// 561 points in 2.67 million -- 0.02% -- because 1334/2000 is exactly 0.667
// and takes no shape penalty. The real cover placed third of three.
//
// Measured across a 3,840-book library: 3,610 books declare a cover, and on
// 617 of them the geometry heuristic picked a different image -- repeatedly
// back-matter advertisements. So the order is intent first, geometry last.

// coverPick is a chosen cover and the rule that chose it.
type coverPick struct {
	File  *zip.File
	Score int
	Rule  string
}

// chooseCoverInEPUB picks the cover by what the book says, and falls back to
// geometry only when it says nothing usable.
//
// The rules, in order:
//  1. a manifest item with properties="cover-image" (the EPUB3 declaration)
//  2. <meta name="cover"> pointing at a manifest item (the EPUB2 convention)
//  3. a manifest item whose id or filename says "cover"
//  4. the best-scoring image by shape and size
//
// A declared image still has to be usable: a declaration pointing at a 23x23
// icon or an undecodable entry falls through rather than being served.
func chooseCoverInEPUB(files []*zip.File) coverPick {
	opf, opfDir, ok := parseManifest(files)
	if ok {
		for _, rule := range []struct {
			name string
			find func() string
		}{
			{"properties=cover-image", func() string { return coverByProperties(opf, opfDir) }},
			{"meta name=cover", func() string { return coverByMetaName(opf, opfDir) }},
			{"manifest id or filename says cover", func() string { return coverByNamedItem(opf, opfDir) }},
		} {
			zipPath := rule.find()
			if zipPath == "" {
				continue
			}
			f := findZipFile(files, zipPath)
			if f == nil {
				continue
			}
			score, usable := scoreImageEntry(f)
			if !usable {
				// The book names an image we cannot use. Saying so beats
				// serving a 23x23 icon because the document asked for it.
				continue
			}
			return coverPick{File: f, Score: score, Rule: rule.name}
		}
	}

	best, score := bestCoverInEPUB(files)
	if best == nil {
		return coverPick{}
	}
	return coverPick{File: best, Score: score, Rule: "best shape and size"}
}

// declaredCoverZipPath is what the book itself says its cover is, by the same
// order of rules, without reading any image.
func declaredCoverZipPath(opf OPF, opfDir string) string {
	if p := coverByProperties(opf, opfDir); p != "" {
		return p
	}
	if p := coverByMetaName(opf, opfDir); p != "" {
		return p
	}
	return coverByNamedItem(opf, opfDir)
}

func coverByProperties(opf OPF, opfDir string) string {
	for _, item := range opf.Manifest {
		if strings.Contains(strings.ToLower(item.Properties), "cover-image") {
			return normalizeZipPath(filepath.Join(opfDir, item.Href))
		}
	}
	return ""
}

func coverByMetaName(opf OPF, opfDir string) string {
	coverID := ""
	for _, m := range opf.Meta {
		if strings.EqualFold(strings.TrimSpace(m.Name), "cover") {
			coverID = strings.TrimSpace(m.Content)
			break
		}
	}
	if coverID == "" {
		return ""
	}
	for _, item := range opf.Manifest {
		if strings.TrimSpace(item.ID) == coverID {
			return normalizeZipPath(filepath.Join(opfDir, item.Href))
		}
	}
	return ""
}

// coverByNamedItem finds a manifest image whose id or filename says cover.
//
// The id matters as much as the filename and was never looked at: Insidious
// declares nothing, but its real cover is manifest id "my-cover-image" while
// the file is named by ISBN. The id was the only signal of intent in the whole
// document and the old scorer, which sees filenames only, could not read it.
func coverByNamedItem(opf OPF, opfDir string) string {
	for _, pass := range []func(ManifestItem) bool{
		func(it ManifestItem) bool { return strings.Contains(strings.ToLower(it.ID), "cover") },
		func(it ManifestItem) bool {
			return strings.Contains(strings.ToLower(filepath.Base(it.Href)), "cover")
		},
	} {
		for _, item := range opf.Manifest {
			if !isImageMediaType(item.MediaType) {
				continue
			}
			if pass(item) {
				return normalizeZipPath(filepath.Join(opfDir, item.Href))
			}
		}
	}
	return ""
}

func isImageMediaType(mt string) bool {
	switch strings.ToLower(strings.TrimSpace(mt)) {
	case "image/jpeg", "image/jpg", "image/png":
		return true
	}
	return false
}

func parseManifest(files []*zip.File) (OPF, string, bool) {
	opfPath, err := findOPFPath(files)
	if err != nil || opfPath == "" {
		return OPF{}, "", false
	}
	raw, err := readZipEntry(files, opfPath)
	if err != nil {
		return OPF{}, "", false
	}
	var opf OPF
	if err := xml.Unmarshal(raw, &opf); err != nil {
		return OPF{}, "", false
	}
	return opf, filepath.Dir(opfPath), true
}

func findZipFile(files []*zip.File, zipPath string) *zip.File {
	for _, f := range files {
		if normalizeZipPath(f.Name) == zipPath {
			return f
		}
	}
	return nil
}

// scoreImageEntry reports an entry's cover score and whether it is usable at
// all. A declaration is trusted about intent, never about suitability.
func scoreImageEntry(f *zip.File) (int, bool) {
	raw, err := readZipEntry([]*zip.File{f}, f.Name)
	if err != nil {
		return 0, false
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, false
	}
	if normalize.AssessCover(f.Name, cfg.Width, cfg.Height) == normalize.CoverUnusable {
		return 0, false
	}
	return normalize.CoverScore(f.Name, cfg.Width, cfg.Height), true
}

// CachedCoverDigest is the digest of the cover currently being served for a
// book, so a caller can tell which candidate is actually on screen instead of
// guessing. Returns false when nothing is cached.
func CachedCoverDigest(bookID int) (string, bool) {
	raw, err := os.ReadFile(coverCachePath(bookID))
	if err != nil || len(raw) == 0 {
		return "", false
	}
	return digestBytes(raw), true
}

func digestBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
