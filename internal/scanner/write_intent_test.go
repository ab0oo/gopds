package scanner

import (
	"archive/zip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// buildArchive writes an EPUB-shaped zip with the given entries, mimetype
// first, so fixtures are valid OCF containers.
func buildArchive(t *testing.T, dir, name string, entries [][2]string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for _, e := range entries {
		w, err := zw.Create(e[0])
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(e[1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func baseArchive() [][2]string {
	return [][2]string{
		{"mimetype", "application/epub+zip"},
		{"META-INF/container.xml", `<container/>`},
		{"content.opf", `<package><metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>T</dc:title></metadata><manifest/></package>`},
		{"text/chapter1.xhtml", `<html><body><p>Call me Ishmael.</p></body></html>`},
		{"images/cover.jpg", "JPEGDATA"},
	}
}

func replaceEntry(entries [][2]string, name, body string) [][2]string {
	out := make([][2]string, 0, len(entries))
	for _, e := range entries {
		if e[0] == name {
			out = append(out, [2]string{name, body})
			continue
		}
		out = append(out, e)
	}
	return out
}

func dropEntry(entries [][2]string, name string) [][2]string {
	out := make([][2]string, 0, len(entries))
	for _, e := range entries {
		if e[0] != name {
			out = append(out, e)
		}
	}
	return out
}

// This is the class of bug nothing in the project could previously catch: a
// write that alters a chapter. No metadata rule would notice.
func TestInvarianceRefusesAnUndeclaredChapterChange(t *testing.T) {
	dir := t.TempDir()
	orig := buildArchive(t, dir, "orig.epub", baseArchive())
	bad := buildArchive(t, dir, "bad.epub",
		replaceEntry(baseArchive(), "text/chapter1.xhtml", `<html><body><p>MANGLED.</p></body></html>`))

	err := assertOnlyIntendedEntriesChanged(orig, bad, OPFOnly("content.opf", nil, "metadata write"))
	if err == nil {
		t.Fatal("a chapter was rewritten and the guard allowed it")
	}
	if !strings.Contains(err.Error(), "text/chapter1.xhtml") {
		t.Errorf("error should name the entry, got: %v", err)
	}
}

func TestInvarianceRefusesUndeclaredAddsAndRemovals(t *testing.T) {
	dir := t.TempDir()
	orig := buildArchive(t, dir, "orig.epub", baseArchive())

	added := append(baseArchive(), [2]string{"images/extra.jpg", "X"})
	if err := assertOnlyIntendedEntriesChanged(orig,
		buildArchive(t, dir, "added.epub", added),
		OPFOnly("content.opf", nil, "metadata write")); err == nil {
		t.Error("an undeclared entry was added and allowed")
	}

	if err := assertOnlyIntendedEntriesChanged(orig,
		buildArchive(t, dir, "removed.epub", dropEntry(baseArchive(), "images/cover.jpg")),
		OPFOnly("content.opf", nil, "metadata write")); err == nil {
		t.Error("an undeclared entry was removed and allowed")
	}
}

func TestInvarianceAllowsExactlyWhatWasDeclared(t *testing.T) {
	dir := t.TempDir()
	orig := buildArchive(t, dir, "orig.epub", baseArchive())

	// metadata write: the OPF changes
	opfChanged := replaceEntry(baseArchive(), "content.opf",
		`<package><metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>T</dc:title><dc:subject>SF</dc:subject></metadata><manifest/></package>`)
	if err := assertOnlyIntendedEntriesChanged(orig,
		buildArchive(t, dir, "ok1.epub", opfChanged),
		OPFOnly("content.opf", nil, "metadata write")); err != nil {
		t.Errorf("declared OPF change was refused: %v", err)
	}

	// cover replaced in place: one image entry changes, nothing else
	coverChanged := replaceEntry(baseArchive(), "images/cover.jpg", "NEWJPEGDATA")
	if err := assertOnlyIntendedEntriesChanged(orig,
		buildArchive(t, dir, "ok2.epub", coverChanged),
		WriteIntent{Entries: baseNames("images/cover.jpg"), Reason: "cover replaced in place"}); err != nil {
		t.Errorf("declared cover change was refused: %v", err)
	}

	// cover added: OPF plus the new entry
	coverAdded := append(replaceEntry(baseArchive(), "content.opf",
		`<package><metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>T</dc:title></metadata><manifest><item href="cover.jpg"/></manifest></package>`),
		[2]string{"cover.jpg", "NEW"})
	if err := assertOnlyIntendedEntriesChanged(orig,
		buildArchive(t, dir, "ok3.epub", coverAdded),
		WriteIntent{Entries: baseNames("content.opf", "cover.jpg"), Reason: "cover added"}); err != nil {
		t.Errorf("declared cover addition was refused: %v", err)
	}
}

// A write that forgets to declare anything must be able to change nothing.
func TestZeroIntentPermitsNothing(t *testing.T) {
	dir := t.TempDir()
	orig := buildArchive(t, dir, "orig.epub", baseArchive())
	changed := replaceEntry(baseArchive(), "content.opf", `<package><metadata/></package>`)
	if err := assertOnlyIntendedEntriesChanged(orig,
		buildArchive(t, dir, "c.epub", changed), WriteIntent{}); err == nil {
		t.Error("a write with no declared intent changed an entry and was allowed")
	}
}

func TestInvarianceEnforcesMimetypeFirst(t *testing.T) {
	dir := t.TempDir()
	orig := buildArchive(t, dir, "orig.epub", baseArchive())
	// same entries, mimetype no longer first
	reordered := [][2]string{{"META-INF/container.xml", `<container/>`}}
	for _, e := range baseArchive() {
		if e[0] != "META-INF/container.xml" {
			reordered = append(reordered, e)
		}
	}
	if err := assertOnlyIntendedEntriesChanged(orig,
		buildArchive(t, dir, "re.epub", reordered),
		OPFOnly("content.opf", nil, "metadata write")); err == nil {
		t.Error("mimetype was moved out of first position and allowed")
	}
}

func TestInvarianceRefusesAnUnreadableRewrite(t *testing.T) {
	dir := t.TempDir()
	orig := buildArchive(t, dir, "orig.epub", baseArchive())
	junk := filepath.Join(dir, "junk.epub")
	if err := os.WriteFile(junk, []byte("not a zip"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := assertOnlyIntendedEntriesChanged(orig, junk,
		OPFOnly("content.opf", nil, "metadata write")); err == nil {
		t.Error("an unreadable rewrite was allowed to replace a readable file")
	}
}

func TestEntryPrefixesCoverAnUnknownName(t *testing.T) {
	dir := t.TempDir()
	orig := buildArchive(t, dir, "orig.epub", baseArchive())
	added := append(baseArchive(), [2]string{"images/generated-cover-9f.jpg", "X"})
	if err := assertOnlyIntendedEntriesChanged(orig,
		buildArchive(t, dir, "p.epub", added),
		WriteIntent{EntryPrefixes: []string{"images/generated-cover-"}, Reason: "cover added"}); err != nil {
		t.Errorf("a declared prefix was refused: %v", err)
	}
}
