package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRestoreRefusedWithoutAReferenceRoot(t *testing.T) {
	t.Setenv("METADATA_REFERENCE_ROOT", "")
	s := &Server{}
	rec := httptest.NewRecorder()
	s.HandleRestoreMetadata(rec, httptest.NewRequest(http.MethodPost, "/api/admin/restore-metadata", strings.NewReader(`{}`)))
	if rec.Code != http.StatusPreconditionFailed {
		t.Errorf("status %d, want 412 when no reference root is configured", rec.Code)
	}
}

func TestRestoreRefusedWhenTheReferenceRootIsMissing(t *testing.T) {
	t.Setenv("METADATA_REFERENCE_ROOT", "/nonexistent/backup/root")
	s := &Server{}
	rec := httptest.NewRecorder()
	s.HandleRestoreMetadata(rec, httptest.NewRequest(http.MethodPost, "/api/admin/restore-metadata", strings.NewReader(`{}`)))
	if rec.Code != http.StatusPreconditionFailed {
		t.Errorf("status %d, want 412 for an unreadable reference root", rec.Code)
	}
}

// A repair endpoint that writes by default is the wrong default, on an endpoint
// whose purpose is undoing a bad write.
func TestRestoreDefaultsToDryRun(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("METADATA_REFERENCE_ROOT", dir)
	db, _, _ := agentFixture(t, coAuthored)
	s := &Server{db: db}
	rec := httptest.NewRecorder()
	s.HandleRestoreMetadata(rec, httptest.NewRequest(http.MethodPost, "/api/admin/restore-metadata", strings.NewReader(`{}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"dry_run":true`) {
		t.Errorf("body should report dry_run:true, got %s", rec.Body.String())
	}
}

func TestRestoreRefusesDuringAScan(t *testing.T) {
	t.Setenv("METADATA_REFERENCE_ROOT", t.TempDir())
	s := &Server{}
	s.rebuildState.Running = true
	rec := httptest.NewRecorder()
	s.HandleRestoreMetadata(rec, httptest.NewRequest(http.MethodPost, "/api/admin/restore-metadata", strings.NewReader(`{}`)))
	if rec.Code != http.StatusConflict {
		t.Errorf("status %d, want 409 while a scan holds the writer", rec.Code)
	}
}
