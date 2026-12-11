package scanner

import (
	"archive/zip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestRealCorpusSweep puts every book in a real library through the real write
// paths and asserts that nothing was lost.
//
// The synthetic corpus covers 16 package-document shapes mined from this
// library. That is not the same claim as this one. Four releases of this
// project damaged users' files while their tests passed, every time because
// what was tested was a model of the library rather than the library. This
// test is the property itself: for each book, a write either leaves the file
// alone or changes it without losing a Dublin Core element, an attribute, a
// distinct value, or a single byte of any entry other than the package
// document.
//
// It never writes inside the corpus. Each book is copied to a scratch
// directory, written there, compared, and deleted.
//
//	SWEEP_ROOT=/path/to/library SWEEP_SCRATCH=/path/with/space \
//	  go test ./internal/scanner/ -run TestRealCorpusSweep -timeout 3h -v
//
// SWEEP_LIMIT caps the number of books, for a timing sample.
func TestRealCorpusSweep(t *testing.T) {
	root := os.Getenv("SWEEP_ROOT")
	if root == "" {
		t.Skip("set SWEEP_ROOT to a library to sweep")
	}
	scratch := os.Getenv("SWEEP_SCRATCH")
	if scratch == "" {
		scratch = t.TempDir()
	}
	limit := 0
	if v := os.Getenv("SWEEP_LIMIT"); v != "" {
		limit, _ = strconv.Atoi(v)
	}
	workers := runtime.NumCPU() - 2
	if v := os.Getenv("SWEEP_WORKERS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			workers = n
		}
	}
	if workers < 1 {
		workers = 1
	}

	var books []string
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.EqualFold(filepath.Ext(p), ".epub") {
			return nil
		}
		books = append(books, p)
		return nil
	})
	sort.Strings(books)
	if limit > 0 && len(books) > limit {
		books = books[:limit]
	}
	t.Logf("sweeping %d books with %d workers, scratch=%s", len(books), workers, scratch)

	if err := os.MkdirAll(scratch, 0o755); err != nil {
		t.Fatal(err)
	}

	var (
		mu       sync.Mutex
		failures []string
		refused  []string
		unread   int64
		written  int64
		noop     int64
		done     int64
		start    = time.Now()
	)
	report := func(bucket *[]string, book, msg string) {
		mu.Lock()
		defer mu.Unlock()
		if len(*bucket) < 40 {
			*bucket = append(*bucket, fmt.Sprintf("%s: %s", filepath.Base(book), msg))
		}
	}

	jobs := make(chan string)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for src := range jobs {
				sweepOne(src, scratch, id, &sweepCounters{
					unread: &unread, written: &written, noop: &noop,
					failure: func(b, m string) { report(&failures, b, m) },
					refusal: func(b, m string) { report(&refused, b, m) },
				})
				n := atomic.AddInt64(&done, 1)
				if n%250 == 0 {
					el := time.Since(start)
					t.Logf("  %d/%d in %s (%.1f books/s, eta %s)", n, len(books), el.Round(time.Second),
						float64(n)/el.Seconds(),
						(time.Duration(float64(el) / float64(n) * float64(int64(len(books))-n))).Round(time.Second))
				}
			}
		}(w)
	}
	for _, b := range books {
		jobs <- b
	}
	close(jobs)
	wg.Wait()

	t.Logf("swept %d books in %s", len(books), time.Since(start).Round(time.Second))
	t.Logf("  writes that changed the file: %d", atomic.LoadInt64(&written))
	t.Logf("  writes that were a no-op:     %d", atomic.LoadInt64(&noop))
	t.Logf("  unreadable before any write:  %d", atomic.LoadInt64(&unread))
	t.Logf("  refused by the write guard:   %d", len(refused))
	for _, r := range refused {
		t.Logf("     %s", r)
	}
	if len(failures) > 0 {
		for _, f := range failures {
			t.Errorf("DAMAGE %s", f)
		}
	}
}

type sweepCounters struct {
	unread, written, noop *int64
	failure, refusal      func(book, msg string)
}

// sweepOne copies a book, writes to the copy the way the editor and the
// internal callers do, and compares.
func sweepOne(src, scratch string, worker int, c *sweepCounters) {
	work := filepath.Join(scratch, fmt.Sprintf("w%d.epub", worker))
	ref := filepath.Join(scratch, fmt.Sprintf("w%d-ref.epub", worker))
	defer os.Remove(work)
	defer os.Remove(ref)

	if err := copyFileTo(src, work); err != nil {
		atomic.AddInt64(c.unread, 1)
		return
	}
	if err := copyFileTo(src, ref); err != nil {
		atomic.AddInt64(c.unread, 1)
		return
	}
	live, err := ExtractLiveMetadata(work)
	if err != nil || live == nil {
		atomic.AddInt64(c.unread, 1)
		return
	}
	beforeDoc, err := readOPFFromEPUB(work)
	if err != nil {
		atomic.AddInt64(c.unread, 1)
		return
	}
	before := summariseOPF(beforeDoc)
	beforeEntries, beforeOrder, err := entryDigests(work)
	if err != nil {
		atomic.AddInt64(c.unread, 1)
		return
	}

	// Write 1: what the editor sends when someone changes the series -- every
	// other field read back from the file, nothing declared.
	update := MetadataUpdate{
		Title:       live.Title,
		Creator:     live.Author,
		Language:    live.Language,
		Identifier:  live.Identifier,
		Publisher:   live.Publisher,
		Date:        live.Date,
		Description: live.Description,
		Series:      "Sweep Series",
		SeriesIndex: "1",
		// Subjects deliberately absent, which is what the editor sends when
		// nobody touched the box. Write 3 below covers the case where they did.
	}
	if len(live.Authors) > 1 {
		update.Creators = live.Authors
		update.DeclaredTags = map[string]int{"creator": len(live.Authors)}
	}
	if _, err := UpdateEPUBMetadata(work, update); err != nil {
		if strings.Contains(err.Error(), "refusing to write") {
			c.refusal(src, err.Error())
		} else {
			c.failure(src, "write 1 errored: "+err.Error())
		}
		return
	}
	if msg := sweepCompare(src, ref, work, before, beforeEntries, beforeOrder, update.declaredTags()); msg != "" {
		c.failure(src, "write 1: "+msg)
		return
	}

	// Write 2: the internal-caller shape -- only the series, every other field
	// left at its zero value and nothing declared. This must take nothing away.
	afterDoc, err := readOPFFromEPUB(work)
	if err != nil {
		c.failure(src, "unreadable after write 1: "+err.Error())
		return
	}
	mid := summariseOPF(afterDoc)
	midEntries, midOrder, err := entryDigests(work)
	if err != nil {
		c.failure(src, "entries unreadable after write 1: "+err.Error())
		return
	}
	if err := copyFileTo(work, ref); err != nil {
		c.failure(src, "scratch copy failed: "+err.Error())
		return
	}
	partial := MetadataUpdate{Title: live.Title, Series: "Sweep Series 2", SeriesIndex: "2"}
	if _, err := UpdateEPUBMetadata(work, partial); err != nil {
		if strings.Contains(err.Error(), "refusing to write") {
			c.refusal(src, "partial write refused: "+err.Error())
		} else {
			c.failure(src, "write 2 errored: "+err.Error())
		}
		return
	}
	if msg := sweepCompare(src, ref, work, mid, midEntries, midOrder, nil); msg != "" {
		c.failure(src, "write 2 (a partial update): "+msg)
		return
	}

	// Write 3: a declared subject edit -- the box edited and saved. The list
	// is authoritative, so it may prune, but only to what it names.
	afterTwo, err := readOPFFromEPUB(work)
	if err != nil {
		c.failure(src, "unreadable after write 2: "+err.Error())
		return
	}
	second := summariseOPF(afterTwo)
	secondEntries, secondOrder, err := entryDigests(work)
	if err != nil {
		c.failure(src, "entries unreadable after write 2: "+err.Error())
		return
	}
	if err := copyFileTo(work, ref); err != nil {
		c.failure(src, "scratch copy failed: "+err.Error())
		return
	}
	subjects := append(append([]string(nil), live.Subjects...), "Sweep Subject")
	subjectEdit := MetadataUpdate{
		Title:        live.Title,
		Subjects:     subjects,
		DeclaredTags: map[string]int{"subject": len(subjects)},
	}
	if _, err := UpdateEPUBMetadata(work, subjectEdit); err != nil {
		if strings.Contains(err.Error(), "refusing to write") {
			c.refusal(src, "subject edit refused: "+err.Error())
		} else {
			c.failure(src, "write 3 errored: "+err.Error())
		}
		return
	}
	if msg := sweepCompare(src, ref, work, second, secondEntries, secondOrder, subjectEdit.declaredTags()); msg != "" {
		c.failure(src, "write 3 (a declared subject edit): "+msg)
		return
	}
	if got, err := ExtractLiveMetadata(work); err != nil {
		c.failure(src, "unreadable after write 3: "+err.Error())
		return
	} else if !containsValue(got.Subjects, "Sweep Subject") {
		c.failure(src, "write 3 reported success but the new subject is not in the file")
		return
	}

	finalDoc, err := readOPFFromEPUB(work)
	if err != nil {
		c.failure(src, "unreadable after write 3: "+err.Error())
		return
	}
	if summariseOPF(finalDoc).counts["title"] == 0 && before.counts["title"] > 0 {
		c.failure(src, "dc:title disappeared across the three writes")
		return
	}
	atomic.AddInt64(c.written, 1)
}

// sweepCompare checks the two properties that matter: the package document
// lost nothing, and no other entry changed at all.
func sweepCompare(src, ref, work string, before opfIntegrity, beforeEntries map[string]string, beforeOrder []string, declared map[string]int) string {
	afterDoc, err := readOPFFromEPUB(work)
	if err != nil {
		return "the rewritten file has no readable package document: " + err.Error()
	}
	if reg := summariseOPF(afterDoc).regressionAgainst(before, declared); reg != nil {
		return reg.Error()
	}
	afterEntries, order, err := entryDigests(work)
	if err != nil {
		return "the rewritten file is not a readable archive: " + err.Error()
	}
	opfPath, err := opfPathOf(work)
	if err != nil {
		return "no package document path: " + err.Error()
	}
	for name, digest := range beforeEntries {
		if name == opfPath {
			continue
		}
		got, ok := afterEntries[name]
		if !ok {
			return "entry " + name + " was removed"
		}
		if got != digest {
			return "entry " + name + " changed, and only the package document may"
		}
	}
	for name := range afterEntries {
		if _, ok := beforeEntries[name]; !ok {
			return "entry " + name + " was added"
		}
	}
	// Only a file that STARTED compliant has to stay compliant. Books ship
	// with mimetype buried -- one in this library has it at index 234 -- and
	// the contract is no worse than before, not valid, so that a file which
	// arrives broken stays editable instead of becoming permanently
	// read-only.
	wasFirst := len(beforeOrder) > 0 && beforeOrder[0] == "mimetype"
	isFirst := len(order) > 0 && order[0] == "mimetype"
	if wasFirst && !isFirst {
		return "mimetype was the first entry and no longer is"
	}
	return ""
}

// opfPathOf is the archive name of the package document.
func opfPathOf(epubPath string) (string, error) {
	r, err := zip.OpenReader(epubPath)
	if err != nil {
		return "", err
	}
	defer r.Close()
	return findOPFPath(r.File)
}

func containsValue(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

func copyFileTo(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
