// SPDX-License-Identifier: MIT

package scanner

import (
	"archive/zip"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/ab0oo/gopds/internal/database"
)

// The cover cache is DERIVED data.
//
// Every cached cover was extracted from an EPUB that is still in the library,
// so the cache never needs backing up and losing it costs nothing but the time
// to rebuild. The trouble is that it used to be written only by the indexer,
// as a side effect of scanning a book that had changed. So a cache that went
// missing could only be refilled by re-reading all 3,836 books, and until that
// happened the library looked overwhelmingly broken while being entirely
// intact: a catalogue copied without its covers served 70 of 3,836 and every
// other book showed no artwork.
//
// Two things follow. Refilling only the gaps should be cheap, and a cache that
// has plainly gone missing should say so rather than being discovered in the
// UI.

// CoverCacheState describes how much of the cache is present.
type CoverCacheState struct {
	Books   int `json:"books"`
	Cached  int `json:"cached"`
	Missing int `json:"missing"`
}

// Complete reports whether every book has cached artwork.
func (c CoverCacheState) Complete() bool { return c.Missing == 0 }

// InspectCoverCache counts how many books have no cached cover.
func InspectCoverCache(db *database.DB) (CoverCacheState, []database.Book, error) {
	books, err := db.GetAllBooks()
	if err != nil {
		return CoverCacheState{}, nil, err
	}
	state := CoverCacheState{Books: len(books)}
	var missing []database.Book
	for _, b := range books {
		if info, err := os.Stat(coverCachePath(b.ID)); err == nil && info.Size() > 0 {
			state.Cached++
			continue
		}
		state.Missing++
		missing = append(missing, b)
	}
	return state, missing, nil
}

// WarnIfCoverCacheLooksLost logs a warning when the cache is substantially
// absent.
//
// Deliberately a warning and not an error: a brand-new library legitimately has
// no covers yet, and plenty of books have no extractable artwork at all. What
// is worth shouting about is the shape of a cache that went missing -- a full
// catalogue with almost nothing cached -- because the symptom otherwise shows
// up as "most of my library is broken".
func WarnIfCoverCacheLooksLost(db *database.DB) CoverCacheState {
	state, _, err := InspectCoverCache(db)
	if err != nil {
		log.Printf("⚠  could not inspect the cover cache: %v", err)
		return state
	}
	if state.Books == 0 || state.Missing == 0 {
		return state
	}
	share := float64(state.Missing) / float64(state.Books)
	switch {
	case share > 0.5:
		log.Printf("⚠  cover cache looks lost: %d of %d books have no cached cover. "+
			"The cache is derived data and lives in the same directory as the database -- "+
			"if this install was moved or restored, copy the whole data directory, not just "+
			"the .db file. POST /api/admin/covers/fill rebuilds the missing ones.",
			state.Missing, state.Books)
	case state.Missing > 0:
		log.Printf("ℹ  %d of %d books have no cached cover; POST /api/admin/covers/fill "+
			"extracts the ones that can be.", state.Missing, state.Books)
	}
	return state
}

// FillResult reports what a fill pass did.
type FillResult struct {
	Books   int `json:"books"`
	Missing int `json:"missing"`
	Filled  int `json:"filled"`
	// NoArtwork counts books that were read successfully and hold nothing
	// usable as a cover. This is the normal outcome for a plain text release
	// and is not a failure.
	NoArtwork int `json:"no_artwork"`
	// Unreadable counts books whose archive would not open. Previously these
	// were lumped in with NoArtwork, which reported a corrupt file as a book
	// that simply had no picture in it.
	Unreadable int  `json:"unreadable"`
	Failed     int  `json:"failed"`
	DryRun     bool `json:"dry_run"`
	// WouldAttempt is the dry run's answer, and it is deliberately not called
	// "filled": readable books that contain at least one image. Whether any of
	// them holds something shaped like a cover is only known by trying, so this
	// is an upper bound and says so. An earlier version reported every missing
	// book as one it would fill, promised 12 and delivered 0.
	WouldAttempt int      `json:"would_attempt,omitempty"`
	Errors       []string `json:"errors,omitempty"`
}

// FillMissingCovers extracts artwork for books that have no cached cover,
// leaving every existing cached cover alone.
//
// This reads EPUBs and writes the cache. It does not write to any book, so it
// cannot damage the library -- which is why it is safe to run freely, unlike
// anything that touches a package document.
func FillMissingCovers(db *database.DB, limit int, dryRun bool) (FillResult, error) {
	state, missing, err := InspectCoverCache(db)
	if err != nil {
		return FillResult{}, err
	}
	res := FillResult{Books: state.Books, Missing: state.Missing, DryRun: dryRun}
	for _, b := range missing {
		if limit > 0 && res.processed() >= limit {
			break
		}
		if _, statErr := os.Stat(b.Path); statErr != nil {
			res.Failed++
			if len(res.Errors) < 20 {
				res.Errors = append(res.Errors, fmt.Sprintf("%s: %v", b.Path, statErr))
			}
			continue
		}
		// Does the archive open, and does it hold any image at all? Asked
		// before writing, so the same question answers the dry run and
		// separates a corrupt book from one that simply has no picture.
		images, err := countEPUBImages(b.Path)
		if err != nil {
			res.Unreadable++
			if len(res.Errors) < 20 {
				res.Errors = append(res.Errors, fmt.Sprintf("%s: %v", b.Path, err))
			}
			continue
		}
		if images == 0 {
			res.NoArtwork++
			continue
		}
		if dryRun {
			res.WouldAttempt++
			continue
		}
		if err := SaveCover(b.Path, b.ID); err != nil {
			// The archive opened and holds images, but none of them is shaped
			// like a cover -- an illustration or a map, not artwork.
			res.NoArtwork++
			continue
		}
		res.Filled++
	}
	return res, nil
}

func (r FillResult) processed() int {
	return r.Filled + r.NoArtwork + r.Unreadable + r.Failed + r.WouldAttempt
}

// countEPUBImages reports how many image entries a book holds, and whether the
// archive can be read at all.
func countEPUBImages(epubPath string) (int, error) {
	reader, err := zip.OpenReader(epubPath)
	if err != nil {
		return 0, err
	}
	defer reader.Close()
	n := 0
	for _, f := range reader.File {
		low := strings.ToLower(f.Name)
		for _, ext := range []string{".jpg", ".jpeg", ".png", ".gif", ".webp"} {
			if strings.HasSuffix(low, ext) {
				n++
				break
			}
		}
	}
	return n, nil
}
