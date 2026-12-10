package web

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/ab0oo/gopds/internal/scanner"
)

// Restoring Dublin Core elements that earlier releases deleted.
//
// This needs a reference copy of each book from before the damaging write, so
// it cannot be automatic and it cannot be driven from the request body: a
// server endpoint that reads an arbitrary filesystem path supplied by the
// caller is a different and worse problem. The reference root is configuration
// (METADATA_REFERENCE_ROOT); with it unset the endpoint does nothing.
type restoreRequest struct {
	// Paths names specific books, library-relative. Empty means the whole
	// library.
	Paths []string `json:"paths"`
	// DryRun defaults to TRUE. A repair that writes to a library by default,
	// on an endpoint whose whole purpose is undoing a bad write, is not a
	// default worth having.
	DryRun *bool `json:"dry_run"`
	Limit  int   `json:"limit"`
}

type restoreResponse struct {
	DryRun        bool                          `json:"dry_run"`
	ReferenceRoot string                        `json:"reference_root"`
	Examined      int                           `json:"examined"`
	Changed       int                           `json:"changed"`
	Unchanged     int                           `json:"unchanged"`
	NoReference   int                           `json:"no_reference"`
	Errors        int                           `json:"errors"`
	Elements      int                           `json:"elements_restored"`
	Attributes    int                           `json:"attributes_restored"`
	ByField       map[string]int                `json:"by_field,omitempty"`
	Results       []scanner.MetadataRestoration `json:"results,omitempty"`
	Failures      map[string]string             `json:"failures,omitempty"`
}

// HandleRestoreMetadata puts back elements an earlier release deleted.
func (s *Server) HandleRestoreMetadata(w http.ResponseWriter, r *http.Request) {
	refRoot := strings.TrimSpace(os.Getenv("METADATA_REFERENCE_ROOT"))
	if refRoot == "" {
		http.Error(w, "METADATA_REFERENCE_ROOT is not set; a restore needs a reference copy of each book from before the damaging write", http.StatusPreconditionFailed)
		return
	}
	if _, err := os.Stat(refRoot); err != nil {
		http.Error(w, "METADATA_REFERENCE_ROOT is not readable: "+err.Error(), http.StatusPreconditionFailed)
		return
	}

	var req restoreRequest
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	dry := true
	if req.DryRun != nil {
		dry = *req.DryRun
	}

	// A restore walks the library and writes; a scan holds the same writer.
	s.rebuildMu.Lock()
	running := s.rebuildState.Running
	s.rebuildMu.Unlock()
	if running {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "a library scan is running", http.StatusConflict)
		return
	}

	lib := libraryRoot()
	targets := req.Paths
	if len(targets) == 0 {
		books, err := s.db.GetAllBooks()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		for _, b := range books {
			targets = append(targets, b.Path)
		}
	}

	resp := restoreResponse{DryRun: dry, ReferenceRoot: refRoot,
		ByField: map[string]int{}, Failures: map[string]string{}}
	for _, t := range targets {
		if req.Limit > 0 && resp.Changed >= req.Limit {
			break
		}
		p := t
		if !filepath.IsAbs(p) {
			p = filepath.Join(lib, p)
		}
		resp.Examined++
		ref, ok := scanner.ReferenceFor(lib, refRoot, p)
		if !ok {
			resp.NoReference++
			continue
		}
		var res scanner.MetadataRestoration
		var err error
		if dry {
			res, err = scanner.PlanMetadataRestore(p, ref)
		} else {
			res, err = scanner.RestoreMetadataFrom(p, ref)
		}
		if err != nil {
			resp.Errors++
			resp.Failures[filepath.Base(p)] = err.Error()
			continue
		}
		if !res.Needed() {
			resp.Unchanged++
			continue
		}
		resp.Changed++
		resp.Elements += len(res.Elements)
		resp.Attributes += len(res.Attributes)
		for _, e := range res.Elements {
			resp.ByField[e.Tag]++
		}
		resp.Results = append(resp.Results, res)
		if !dry {
			log.Printf("[restore] %s: +%d element(s), %d open tag(s) recovered",
				filepath.Base(p), len(res.Elements), len(res.Attributes))
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}
