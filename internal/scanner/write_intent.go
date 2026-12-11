// SPDX-License-Identifier: MIT

package scanner

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"
)

// Total invariance for in-place EPUB writes.
//
// Every guard before this one asked a question about the package document:
// did a dc:creator survive, did an opf:scheme survive, does unique-identifier
// still resolve. Each was an improvement and each shared the same flaw -- it
// could only catch what someone had thought to ask about. The list grew every
// time damage was found, which is the definition of a lagging indicator.
//
// An entry-by-entry comparison of 2,206 books one release had written found 107
// where something OTHER than the package document differed: 95 content
// documents altered, 22 image entries deleted, 28 added. Most of that was
// intended cover work. None of it was verified by anything, and a bug that
// mangled a chapter would have passed every guard the project had.
//
// So the rule is inverted. A write states which entries it intends to touch,
// and EVERY other entry in the archive must come out byte-identical. The
// question stops being "did we lose something we thought to check for" and
// becomes "did we change anything we did not mean to", which has a complete
// answer.

// WriteIntent is the set of archive entries a rewrite is permitted to change,
// add or remove, plus the metadata fields it deliberately empties.
//
// The zero value permits nothing, which is the right default: a write that
// forgets to declare its intent is refused rather than trusted.
type WriteIntent struct {
	// Entries may be changed, added or removed. Exact archive names.
	Entries map[string]bool
	// EntryPrefixes covers writes that cannot know an entry's exact name in
	// advance -- a cover image whose filename comes from the package document.
	// Kept deliberately rare: a prefix is a hole in the invariant.
	EntryPrefixes []string
	// DeclaredTags are the Dublin Core fields the caller supplies a value
	// for, mapped to how many values it supplies. Only these may shed
	// elements, and never below that count, so the metadata checks stay in
	// force on every field the caller did not speak for.
	DeclaredTags map[string]int
	// Reason names the operation, so a refusal says what was being attempted.
	Reason string
}

func (w WriteIntent) permits(entry string) bool {
	if w.Entries[entry] {
		return true
	}
	for _, p := range w.EntryPrefixes {
		if p != "" && strings.HasPrefix(entry, p) {
			return true
		}
	}
	return false
}

// OPFOnly is the intent of a metadata write: the package document and nothing
// else.
func OPFOnly(opfPath string, declared map[string]int, reason string) WriteIntent {
	return WriteIntent{
		Entries:      map[string]bool{opfPath: true},
		DeclaredTags: declared,
		Reason:       reason,
	}
}

// entryDigests lists every entry in an archive with a digest of its content.
func entryDigests(path string) (map[string]string, []string, error) {
	r, err := zip.OpenReader(path)
	if err != nil {
		return nil, nil, err
	}
	defer r.Close()
	digests := map[string]string{}
	order := make([]string, 0, len(r.File))
	for _, f := range r.File {
		if f.FileInfo().IsDir() {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, nil, err
		}
		h := sha256.New()
		if _, err := io.Copy(h, rc); err != nil {
			rc.Close()
			return nil, nil, err
		}
		rc.Close()
		digests[f.Name] = hex.EncodeToString(h.Sum(nil))
		order = append(order, f.Name)
	}
	return digests, order, nil
}

// assertOnlyIntendedEntriesChanged refuses a rewrite that touched an entry it
// never said it would.
//
// This is the whole invariant. It does not know what a cover is, what metadata
// means, or which release had which bug; it only knows which entries were
// declared. A new write path gets this protection by existing, and a write path
// that declares nothing cannot modify anything.
func assertOnlyIntendedEntriesChanged(originalPath, rewrittenPath string, intent WriteIntent) error {
	before, beforeOrder, err := entryDigests(originalPath)
	if err != nil {
		// No readable baseline means nothing to protect; the metadata checks
		// still run, and a write to an unreadable file is its own problem.
		return nil
	}
	after, afterOrder, err := entryDigests(rewrittenPath)
	if err != nil {
		return fmt.Errorf("rewritten EPUB is unreadable, refusing to replace the original: %w", err)
	}

	var changed, removed, added []string
	for name, dig := range before {
		switch newDig, present := after[name]; {
		case !present:
			if !intent.permits(name) {
				removed = append(removed, name)
			}
		case newDig != dig:
			if !intent.permits(name) {
				changed = append(changed, name)
			}
		}
	}
	for name := range after {
		if _, present := before[name]; !present && !intent.permits(name) {
			added = append(added, name)
		}
	}
	sort.Strings(changed)
	sort.Strings(removed)
	sort.Strings(added)

	var parts []string
	if len(changed) > 0 {
		parts = append(parts, fmt.Sprintf("changed %s", summariseEntries(changed)))
	}
	if len(removed) > 0 {
		parts = append(parts, fmt.Sprintf("removed %s", summariseEntries(removed)))
	}
	if len(added) > 0 {
		parts = append(parts, fmt.Sprintf("added %s", summariseEntries(added)))
	}
	if len(parts) > 0 {
		what := intent.Reason
		if what == "" {
			what = "this write"
		}
		return fmt.Errorf("%s touched entries it did not declare: %s",
			what, strings.Join(parts, "; "))
	}

	// The mimetype entry must stay first and stored, or the archive stops
	// being a valid OCF container regardless of its contents.
	if len(beforeOrder) > 0 && beforeOrder[0] == "mimetype" {
		if len(afterOrder) == 0 || afterOrder[0] != "mimetype" {
			return fmt.Errorf("mimetype is no longer the first entry")
		}
	}
	return nil
}

// summariseEntries keeps a refusal readable when a write went badly wrong.
func summariseEntries(names []string) string {
	const show = 4
	if len(names) <= show {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:show], ", "), len(names)-show)
}

// baseNames is a convenience for declaring an intent over a handful of entries.
func baseNames(names ...string) map[string]bool {
	out := map[string]bool{}
	for _, n := range names {
		if n = strings.TrimSpace(n); n != "" {
			out[filepath.ToSlash(n)] = true
		}
	}
	return out
}
