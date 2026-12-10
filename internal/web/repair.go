// SPDX-License-Identifier: MIT

package web

import (
	"encoding/json"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ab0oo/gopds/internal/scanner"
)

// Every gopds release up to v0.1.0 damaged some of the EPUBs it wrote (see
// scanner.RepairEPUB). The repair is never run on its own: at startup the
// library is only inspected, read-only, and an admin is shown what was found
// and asked. Nothing is written until they press the button.

// repairBook is one affected book, by path relative to the library root.
type repairBook struct {
	Path   string             `json:"path"`
	Repair scanner.EPUBRepair `json:"repair"`
	Error  string             `json:"error,omitempty"`
}

type repairStatus struct {
	Checking  bool         `json:"checking"`
	CheckedAt time.Time    `json:"checked_at,omitempty"`
	Checked   int          `json:"checked"`
	Applying  bool         `json:"applying"`
	Done      int          `json:"done"`
	Repaired  int          `json:"repaired"`
	Failed    int          `json:"failed"`
	Books     []repairBook `json:"books"`
	// Totals are counted over Books still needing repair.
	Needing         int `json:"needing"`
	Mimetype        int `json:"mimetype"`
	CoverPages      int `json:"cover_pages"`
	EPUB2Attributes int `json:"epub2_attributes"`
	DroppedImages   int `json:"dropped_images"`
	LeftAlone       int `json:"left_alone"`
}

type repairState struct {
	mu sync.Mutex
	st repairStatus
}

func (rs *repairState) snapshot() repairStatus {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	st := rs.st
	st.Books = append([]repairBook(nil), rs.st.Books...)
	return st
}

// recount refreshes the totals; the caller holds mu.
func (rs *repairState) recount() {
	st := &rs.st
	st.Needing, st.Mimetype, st.CoverPages, st.EPUB2Attributes, st.DroppedImages, st.LeftAlone = 0, 0, 0, 0, 0, 0
	for _, b := range st.Books {
		r := b.Repair
		if r.Needed() {
			st.Needing++
		}
		if r.Mimetype {
			st.Mimetype++
		}
		if len(r.CoverRefs) > 0 {
			st.CoverPages++
		}
		if r.EPUB2Properties {
			st.EPUB2Attributes++
		}
		st.DroppedImages += len(r.DroppedItems)
		st.LeftAlone += len(r.Unrepaired)
	}
}

// StartRepairCheck inspects the library in the background, read-only, and
// logs what it finds. Called once from main.
func (s *Server) StartRepairCheck() {
	go s.runRepairCheck()
}

func (s *Server) runRepairCheck() {
	rs := &s.repair
	rs.mu.Lock()
	if rs.st.Checking || rs.st.Applying {
		rs.mu.Unlock()
		return
	}
	rs.st.Checking = true
	rs.st.Checked = 0
	rs.mu.Unlock()

	root := libraryRoot()
	var books []repairBook
	checked := 0
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.EqualFold(filepath.Ext(p), ".epub") {
			return nil
		}
		checked++
		if checked%200 == 0 {
			rs.mu.Lock()
			rs.st.Checked = checked
			rs.mu.Unlock()
		}
		r, perr := scanner.PlanEPUBRepair(p)
		if perr != nil || !(r.Needed() || len(r.Unrepaired) > 0) {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		books = append(books, repairBook{Path: filepath.ToSlash(rel), Repair: r})
		return nil
	})
	sort.Slice(books, func(i, j int) bool { return books[i].Path < books[j].Path })

	rs.mu.Lock()
	rs.st.Checking = false
	rs.st.CheckedAt = time.Now()
	rs.st.Checked = checked
	rs.st.Books = books
	rs.recount()
	st := rs.st
	rs.mu.Unlock()

	if st.Needing > 0 {
		log.Printf("[repair] %d of %d EPUBs carry damage from earlier gopds releases (%d mimetype headers, %d cover pages). Nothing has been changed; an admin can review and repair them from the web UI. See README, \"Repairing damage from earlier releases\".",
			st.Needing, checked, st.Mimetype, st.CoverPages)
	} else {
		log.Printf("[repair] checked %d EPUBs: no damage from earlier gopds releases found", checked)
	}
}

// HandleRepairStatus reports what the check found.
func (s *Server) HandleRepairStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.repair.snapshot())
}

// HandleRepairCheck re-runs the read-only check.
func (s *Server) HandleRepairCheck(w http.ResponseWriter, r *http.Request) {
	go s.runRepairCheck()
	w.WriteHeader(http.StatusAccepted)
}

// HandleRepairApply repairs every book the check found, or the paths given.
// The request must say {"confirm": true}: the admin has been told what will
// change and has agreed to it.
func (s *Server) HandleRepairApply(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Confirm bool     `json:"confirm"`
		Paths   []string `json:"paths"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !req.Confirm {
		http.Error(w, `repairs change your EPUB files; send {"confirm": true} to go ahead`, http.StatusBadRequest)
		return
	}
	s.rebuildMu.Lock()
	scanning := s.rebuildState.Running
	s.rebuildMu.Unlock()
	if scanning {
		http.Error(w, "a library scan is running; try again when it finishes", http.StatusConflict)
		return
	}

	rs := &s.repair
	rs.mu.Lock()
	if rs.st.Checking || rs.st.Applying {
		rs.mu.Unlock()
		http.Error(w, "a check or repair is already running", http.StatusConflict)
		return
	}
	want := map[string]bool{}
	for _, p := range req.Paths {
		want[p] = true
	}
	var todo []string
	for _, b := range rs.st.Books {
		if b.Repair.Needed() && (len(want) == 0 || want[b.Path]) {
			todo = append(todo, b.Path)
		}
	}
	rs.st.Applying = true
	rs.st.Done, rs.st.Repaired, rs.st.Failed = 0, 0, 0
	rs.mu.Unlock()

	go s.runRepair(todo)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]int{"queued": len(todo)})
}

func (s *Server) runRepair(paths []string) {
	root := libraryRoot()
	rs := &s.repair
	log.Printf("[repair] repairing %d EPUBs at an admin's request", len(paths))
	for _, rel := range paths {
		full := filepath.Join(root, filepath.FromSlash(rel))
		// Serialised with curation and webhook indexing, which also write
		// EPUBs.
		s.dbWriteMu.Lock()
		got, err := scanner.RepairEPUB(full)
		if err == nil && got.Needed() {
			s.recordRepairedModTime(rel, full)
		}
		after, perr := scanner.PlanEPUBRepair(full)
		s.dbWriteMu.Unlock()

		rs.mu.Lock()
		rs.st.Done++
		for i := range rs.st.Books {
			if rs.st.Books[i].Path != rel {
				continue
			}
			if err != nil {
				rs.st.Books[i].Error = err.Error()
			} else if perr == nil {
				rs.st.Books[i].Repair = after
				rs.st.Books[i].Error = ""
			}
		}
		if err != nil {
			rs.st.Failed++
			log.Printf("[repair] %s: not repaired: %v", rel, err)
		} else {
			rs.st.Repaired++
			log.Printf("[repair] %s: %s", rel, scanner.FormatRepair(got))
		}
		rs.recount()
		rs.mu.Unlock()
	}
	rs.mu.Lock()
	rs.st.Applying = false
	st := rs.st
	rs.mu.Unlock()
	log.Printf("[repair] finished: %d repaired, %d failed, %d still needing repair", st.Repaired, st.Failed, st.Needing)
}

// recordRepairedModTime advances the stored file time of a repaired book, so
// the next scan leaves it alone: the repair changed nothing gopds indexes.
func (s *Server) recordRepairedModTime(rel, full string) {
	if s.db == nil {
		return
	}
	info, err := os.Stat(full)
	if err != nil {
		return
	}
	id, _, ok, err := s.db.FindBookByRelPath(rel)
	if err != nil || !ok {
		return
	}
	if err := s.db.AdvanceBookModTime(id, info.ModTime()); err != nil {
		log.Printf("[repair] %s: could not record the new file time: %v", rel, err)
	}
}
