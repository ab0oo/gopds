package scanner

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

// fileDigest is how "the write was refused and the file is untouched" is
// proved, rather than inferred from an error being returned.
func fileDigest(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// writePath is one operation that modifies an EPUB in place.
type writePath struct {
	name string
	run  func(t *testing.T, path string, ref string) error
}

func writePaths(t *testing.T) []writePath {
	cover := tinyJPEG(t)
	return []writePath{
		{"metadata read-modify-write", func(t *testing.T, path, _ string) error {
			live, err := ExtractLiveMetadata(path)
			if err != nil {
				return err
			}
			_, err = UpdateEPUBMetadata(path, MetadataUpdate{
				Title: live.Title, Creator: live.Author, Creators: live.Authors,
				Identifiers: live.Identifiers, Language: live.Language,
				Publisher: live.Publisher, Date: live.Date,
				Description: "A replacement description.",
				Subjects:    append(live.Subjects, "Added Subject"),
			})
			return err
		}},
		{"series write", func(t *testing.T, path, _ string) error {
			_, err := UpdateEPUBSeries(path, "A Series", "3")
			return err
		}},
		{"cover replaced in place", func(t *testing.T, path, _ string) error {
			_, err := ReplaceCoverImageInPlace(path, cover)
			return err
		}},
		{"cover added", func(t *testing.T, path, _ string) error {
			return AddCoverImage(path, cover)
		}},
		{"cover bytes written", func(t *testing.T, path, _ string) error {
			return WriteCoverBytesToEPUB(path, cover)
		}},
		{"repair", func(t *testing.T, path, _ string) error {
			_, err := RepairEPUB(path)
			return err
		}},
		{"metadata restore", func(t *testing.T, path, ref string) error {
			_, err := RestoreMetadataFrom(path, ref)
			return err
		}},
	}
}

// TestCorpusInvariance is the release gate.
//
// For every package-document shape found in a real library, and every write
// path in the project, it asserts the one invariant that does not depend on
// anyone having predicted the bug: a write either leaves the file byte-for-byte
// alone, or changes it without losing any Dublin Core element, attribute or
// distinct value -- and never silently mangles an entry it had no business
// touching, which the per-path intent checks enforce inside the writers.
//
// Every defect this project shipped would have failed this test before merge.
func TestCorpusInvariance(t *testing.T) {
	books := corpus()
	for _, b := range corpus() {
		books = append(books, mimetypeNotFirst(b))
	}
	paths := writePaths(t)
	t.Logf("corpus: %d shapes x %d write paths = %d cases", len(books), len(paths), len(books)*len(paths))

	for _, b := range books {
		for _, wp := range paths {
			t.Run(b.name+"/"+wp.name, func(t *testing.T) {
				dir := t.TempDir()
				refDir := filepath.Join(dir, "ref")
				if err := os.MkdirAll(refDir, 0o755); err != nil {
					t.Fatal(err)
				}
				path := b.write(t, dir)
				// a pristine copy, so the restore path has something to
				// restore from
				ref := b.write(t, refDir)

				before := summariseOPF(mustOPF(t, path))
				digestBefore := fileDigest(t, path)

				err := wp.run(t, path, ref)

				// The file must still be a readable EPUB whatever happened.
				doc, rerr := readOPFFromEPUB(path)
				if rerr != nil {
					t.Fatalf("file is no longer readable after %q (err=%v): %v", wp.name, err, rerr)
				}

				if err != nil {
					// Refused is fine -- but then nothing may have changed.
					if fileDigest(t, path) != digestBefore {
						t.Fatalf("%q failed yet modified the file: %v", wp.name, err)
					}
					return
				}
				if reg := summariseOPF(doc).regressionAgainst(before, nil); reg != nil {
					t.Fatalf("%q lost metadata: %v", wp.name, reg)
				}
			})
		}
	}
}

func mustOPF(t *testing.T, path string) []byte {
	t.Helper()
	doc, err := readOPFFromEPUB(path)
	if err != nil {
		t.Fatalf("fixture has no readable OPF: %v", err)
	}
	return doc
}

// TestCorpusWritesAreAccepted is the other half of the gate, and the half that
// turns it into a pre-merge bug detector.
//
// Invariance alone is satisfied by refusing everything: a writer that rejects
// every book damages nothing and is also useless. So every shape in the corpus
// must ACCEPT its writes. A refusal here means the writer cannot handle a
// package-document shape that exists in a real library -- which is a
// regression even though no file was harmed.
//
// This is the assertion that fails on the historical bugs. Restoring the
// pre-v0.0.8 writer takes it from 8 shapes accepted to 5: the guard turns the
// damage into refusals for epub3-refines-subtitle, repeated-fields and
// contradictory-language, and this test is what notices.
func TestCorpusWritesAreAccepted(t *testing.T) {
	cover := tinyJPEG(t)
	for _, b := range corpus() {
		t.Run(b.name, func(t *testing.T) {
			dir := t.TempDir()
			path := b.write(t, dir)

			live, err := ExtractLiveMetadata(path)
			if err != nil {
				t.Fatalf("could not read the shape at all: %v", err)
			}
			before := fileDigest(t, path)
			// Read-modify-write: every field comes back from the file and only
			// the subject list changes. An earlier version of this test omitted
			// Description and was refused on the shape holding three of them --
			// the guard catching a careless caller, which is what it is for.
			if _, err := UpdateEPUBMetadata(path, MetadataUpdate{
				Title: live.Title, Creator: live.Author, Creators: live.Authors,
				Identifier: live.Identifier, Identifiers: live.Identifiers,
				Language: live.Language, Publisher: live.Publisher,
				Date: live.Date, Description: live.Description,
				Series: live.Series, SeriesIndex: live.SeriesIndex,
				Subjects: append(live.Subjects, "Added Subject"),
			}); err != nil {
				t.Fatalf("metadata write refused on a real-world shape: %v", err)
			}
			if fileDigest(t, path) == before {
				t.Error("metadata write reported success but changed nothing")
			}

			// Covers too: a shape that cannot take artwork is just as broken.
			if err := WriteCoverBytesToEPUB(path, cover); err != nil {
				t.Errorf("cover write refused on a real-world shape: %v", err)
			}
		})
	}
}
