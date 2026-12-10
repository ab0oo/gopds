// SPDX-License-Identifier: MIT

package web

import (
	"archive/zip"
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ab0oo/gopds/internal/database"
)

// writeEPUB writes a minimal EPUB whose mimetype entry carries mimeExtra.
func writeEPUB(t *testing.T, path string, mimeExtra []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, _ := zw.CreateHeader(&zip.FileHeader{Name: "mimetype", Method: zip.Store, Extra: mimeExtra})
	_, _ = w.Write([]byte("application/epub+zip"))
	for name, body := range map[string]string{
		"META-INF/container.xml": `<?xml version="1.0"?><container xmlns="urn:oasis:names:tc:opendocument:xmlns:container" version="1.0"><rootfiles><rootfile full-path="content.opf" media-type="application/oebps-package+xml"/></rootfiles></container>`,
		"content.opf":            `<?xml version="1.0"?><package xmlns="http://www.idpf.org/2007/opf" version="2.0" unique-identifier="u"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>T</dc:title><dc:identifier id="u">x</dc:identifier></metadata><manifest><item id="t" href="t.xhtml" media-type="application/xhtml+xml"/></manifest><spine><itemref idref="t"/></spine></package>`,
		"t.xhtml":                `<html><body><p>text</p></body></html>`,
	} {
		w, _ := zw.Create(name)
		_, _ = w.Write([]byte(body))
	}
	_ = zw.Close()
	_ = f.Close()
}

func repairLibrary(t *testing.T) (damaged, clean string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("BOOK_PATH", dir)
	damaged = filepath.Join(dir, "A", "Damaged.epub")
	clean = filepath.Join(dir, "B", "Clean.epub")
	writeEPUB(t, damaged, []byte{0x55, 0x54, 0x05, 0x00, 0x01, 1, 2, 3, 4})
	writeEPUB(t, clean, nil)
	return damaged, clean
}

func waitRepairIdle(t *testing.T, s *Server) repairStatus {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st := s.repair.snapshot(); !st.Checking && !st.Applying {
			return st
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("repair did not finish")
	return repairStatus{}
}

// The startup check only reports; nothing changes until an admin confirms.
func TestRepairCheckReportsWithoutWriting(t *testing.T) {
	damaged, _ := repairLibrary(t)
	before, _ := os.ReadFile(damaged)
	s := &Server{}
	s.runRepairCheck()

	st := s.repair.snapshot()
	if st.Checked != 2 || st.Needing != 1 || st.Mimetype != 1 || len(st.Books) != 1 || st.Books[0].Path != "A/Damaged.epub" {
		t.Fatalf("status = %+v", st)
	}
	after, _ := os.ReadFile(damaged)
	if !bytes.Equal(before, after) {
		t.Fatal("the check wrote to the book")
	}

	// Without an explicit confirm the apply is refused.
	for _, body := range []string{`{}`, `{"confirm": false}`, `not json`} {
		rec := httptest.NewRecorder()
		s.HandleRepairApply(rec, httptest.NewRequest(http.MethodPost, "/api/admin/repair/apply", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: code %d, want 400", body, rec.Code)
		}
	}
	after, _ = os.ReadFile(damaged)
	if !bytes.Equal(before, after) {
		t.Fatal("an unconfirmed apply wrote to the book")
	}
}

func TestRepairApplyRepairsOnConfirm(t *testing.T) {
	damaged, clean := repairLibrary(t)
	cleanBefore, _ := os.ReadFile(clean)
	db, err := database.New(filepath.Join(t.TempDir(), "gopds.db"))
	if err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(damaged)
	if _, err := db.SaveBook(database.Book{Path: damaged, RelPath: "A/Damaged.epub", Title: "T", ModTime: info.ModTime()}); err != nil {
		t.Fatal(err)
	}
	// Make sure the repair's write lands on a later file time.
	time.Sleep(20 * time.Millisecond)
	s := &Server{db: db}
	s.runRepairCheck()

	rec := httptest.NewRecorder()
	s.HandleRepairApply(rec, httptest.NewRequest(http.MethodPost, "/api/admin/repair/apply", strings.NewReader(`{"confirm": true}`)))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("code %d: %s", rec.Code, rec.Body.String())
	}
	st := waitRepairIdle(t, s)
	if st.Repaired != 1 || st.Failed != 0 || st.Needing != 0 {
		t.Errorf("status = %+v", st)
	}
	r, err := zip.OpenReader(damaged)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.File[0].Extra) != 0 {
		t.Error("mimetype still carries the extra field")
	}
	r.Close()
	// The repair changed nothing gopds indexes, so the next scan must not
	// re-read (and re-score) the book.
	if info, _ := os.Stat(damaged); db.NeedsReScan(damaged, info.ModTime()) {
		t.Error("a repaired book would be re-indexed by the next scan")
	}
	if cleanAfter, _ := os.ReadFile(clean); !bytes.Equal(cleanBefore, cleanAfter) {
		t.Error("a clean book was rewritten")
	}
}

// A library scan owns the files while it runs.
func TestRepairApplyWaitsForAScan(t *testing.T) {
	repairLibrary(t)
	s := &Server{}
	s.runRepairCheck()
	s.rebuildState.Running = true
	rec := httptest.NewRecorder()
	s.HandleRepairApply(rec, httptest.NewRequest(http.MethodPost, "/api/admin/repair/apply", strings.NewReader(`{"confirm": true}`)))
	if rec.Code != http.StatusConflict {
		t.Errorf("code %d, want 409", rec.Code)
	}
}

// The repair endpoints are admin-only.
func TestRepairRoutesNeedAuth(t *testing.T) {
	repairLibrary(t)
	s := &Server{adminUser: "admin", adminPass: "pw", sessions: map[string]authSession{}}
	router := s.Router()
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/admin/repair"},
		{http.MethodPost, "/api/admin/repair/check"},
		{http.MethodPost, "/api/admin/repair/apply"},
	} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{"confirm": true}`)))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s: code %d, want 401", tc.method, tc.path, rec.Code)
		}
	}
}
