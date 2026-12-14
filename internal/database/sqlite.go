// SPDX-License-Identifier: MIT

package database

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ab0oo/gopds/internal/normalize"
	_ "modernc.org/sqlite" // Pure Go driver, no CGO needed
)

type Book struct {
	ID          int       `json:"id"`
	Path        string    `json:"path"`
	Title       string    `json:"title"`
	Author      string    `json:"author"`
	Description string    `json:"description"`
	Category    string    `json:"category"`
	Subcategory string    `json:"subcategory"`
	Series      string    `json:"series"`
	SeriesIndex string    `json:"series_index"`
	ModTime     time.Time `json:"mod_time"`
	// RelPath is the file's path relative to the library root, slash
	// separated. Unlike Path it survives the library being mounted somewhere
	// else, so it is what ties a moved file back to its existing row.
	RelPath string `json:"-"`
}

type DB struct {
	conn *sql.DB
}

const booksTableDDL = `
CREATE TABLE IF NOT EXISTS books (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	path TEXT UNIQUE,
	title TEXT,
	author TEXT,
	description TEXT,
	category TEXT,
	subcategory TEXT,
	series TEXT,
	series_index TEXT,
	mod_time DATETIME,
	rel_path TEXT
);`

// book_enrichment records what we know *about* each book's metadata quality,
// separate from the metadata itself. It is keyed by book id, so book ids must
// stay stable: a rebuild re-reads rows in place rather than dropping them.
const enrichmentTableDDL = `
CREATE TABLE IF NOT EXISTS book_enrichment (
	book_id       INTEGER PRIMARY KEY,
	quality       INTEGER NOT NULL DEFAULT 0,
	review_flags  TEXT NOT NULL DEFAULT '',
	meta_source   TEXT NOT NULL DEFAULT 'epub',
	cover_source  TEXT NOT NULL DEFAULT 'epub',
	locked        INTEGER NOT NULL DEFAULT 0,
	last_checked  DATETIME
);`

// enrich_proposals keeps what an upstream lookup suggested for a book so the
// suggestion survives the run that produced it. Enrichment used to hold its
// proposals in memory and discard everything except the description, which
// meant a caller had to re-run a whole pass to recover data the server had
// already fetched. One row per (book, field); re-proposing a field replaces it.
const proposalsTableDDL = `
CREATE TABLE IF NOT EXISTS enrich_proposals (
	book_id     INTEGER NOT NULL,
	field       TEXT NOT NULL,
	old_value   TEXT NOT NULL DEFAULT '',
	new_value   TEXT NOT NULL DEFAULT '',
	source      TEXT NOT NULL DEFAULT '',
	confidence  TEXT NOT NULL DEFAULT '',
	proposed_at DATETIME,
	applied_at  DATETIME,
	PRIMARY KEY (book_id, field)
);`

const saveProposalSQL = `
	INSERT INTO enrich_proposals (book_id, field, old_value, new_value, source, confidence, proposed_at, applied_at)
	VALUES (?, ?, ?, ?, ?, ?, ?, NULL)
	ON CONFLICT(book_id, field) DO UPDATE SET
		old_value=excluded.old_value,
		new_value=excluded.new_value,
		source=excluded.source,
		confidence=excluded.confidence,
		proposed_at=excluded.proposed_at,
		applied_at=NULL`

const saveEnrichmentSQL = `
	INSERT INTO book_enrichment (book_id, quality, review_flags, meta_source, cover_source, last_checked)
	VALUES (?, ?, ?, ?, ?, ?)
	ON CONFLICT(book_id) DO UPDATE SET
		quality=excluded.quality,
		review_flags=excluded.review_flags,
		last_checked=excluded.last_checked
	WHERE book_enrichment.locked = 0`

// RETURNING id is required for correctness here: on the DO UPDATE path
// LastInsertId() reports the most recent *insert* rowid, not this row's id,
// which previously caused covers to be filed under the wrong book on rescan.
const saveBookSQL = `
	INSERT INTO books (path, title, author, description, category, subcategory, series, series_index, mod_time, rel_path)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, nullif(?, ''))
	ON CONFLICT(path) DO UPDATE SET
		rel_path=coalesce(excluded.rel_path, books.rel_path),
		title=excluded.title,
		author=excluded.author,
		description=excluded.description,
		category=excluded.category,
		subcategory=excluded.subcategory,
		series=excluded.series,
		series_index=excluded.series_index,
		mod_time=excluded.mod_time
	RETURNING id`

func New(dbPath string) (*DB, error) {
	// SQLite reports a bare "unable to open database file" when the parent
	// directory is missing, so create it up front for a clearer failure mode.
	if dir := filepath.Dir(dbPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, fmt.Errorf("create database directory %s: %w", dir, err)
		}
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, err
	}

	// Pragmas tuned for scan-heavy workloads.
	if _, err := db.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		return nil, err
	}
	if _, err := db.Exec(`PRAGMA synchronous=NORMAL`); err != nil {
		return nil, err
	}
	if _, err := db.Exec(`PRAGMA temp_store=MEMORY`); err != nil {
		return nil, err
	}
	if _, err := db.Exec(`PRAGMA busy_timeout=5000`); err != nil {
		return nil, err
	}

	if _, err := db.Exec(booksTableDDL); err != nil {
		return nil, err
	}
	if _, err := db.Exec(enrichmentTableDDL); err != nil {
		return nil, err
	}
	if _, err := db.Exec(proposalsTableDDL); err != nil {
		return nil, err
	}
	if err := ensureBooksColumns(db); err != nil {
		return nil, err
	}
	if err := ensureEnrichmentColumns(db); err != nil {
		return nil, err
	}

	d := &DB{conn: db}
	if err := d.normalizeCategoryLabels(); err != nil {
		return nil, fmt.Errorf("normalize category labels: %w", err)
	}
	return d, nil
}

// normalizeCategoryLabels rewrites stored categories and subcategories into
// normalize.CategoryLabel form. Labels are cleaned as books are saved, but an
// unchanged file is never re-read, so rows saved before that would otherwise
// keep variants like "Fantasy fiction" beside "Fantasy Fiction" until a full
// rebuild. Only the distinct pairs are read, so this is cheap to run at every
// start.
func (db *DB) normalizeCategoryLabels() error {
	rows, err := db.conn.Query(`SELECT DISTINCT coalesce(category,''), coalesce(subcategory,'') FROM books`)
	if err != nil {
		return err
	}
	type pair struct{ category, subcategory string }
	var stale []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.category, &p.subcategory); err != nil {
			rows.Close()
			return err
		}
		if normalize.CategoryLabel(p.category) != p.category || normalize.CategoryLabel(p.subcategory) != p.subcategory {
			stale = append(stale, p)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(stale) == 0 {
		return nil
	}

	tx, err := db.conn.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, p := range stale {
		if _, err := tx.Exec(`UPDATE books SET category = ?, subcategory = ? WHERE coalesce(category,'') = ? AND coalesce(subcategory,'') = ?`,
			normalize.CategoryLabel(p.category), normalize.CategoryLabel(p.subcategory), p.category, p.subcategory); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// NeedsReScan checks if the file at 'path' has been modified since last scan
func (db *DB) NeedsReScan(path string, currentModTime time.Time) bool {
	var lastMod time.Time
	err := db.conn.QueryRow("SELECT mod_time FROM books WHERE path = ?", path).Scan(&lastMod)
	if err == sql.ErrNoRows {
		return true // New book
	}
	return currentModTime.After(lastMod) // Re-scan if file is newer than DB entry
}

func (db *DB) SaveBook(b Book) (int64, error) {
	var id int64
	err := db.conn.QueryRow(saveBookSQL, b.Path, b.Title, b.Author, b.Description,
		normalize.CategoryLabel(b.Category), normalize.CategoryLabel(b.Subcategory), b.Series, b.SeriesIndex, b.ModTime, b.RelPath).Scan(&id)
	if err != nil {
		return 0, err
	}
	return id, nil
}

func (db *DB) Begin() (*sql.Tx, error) {
	return db.conn.Begin()
}

func (db *DB) SaveBookTx(tx *sql.Tx, b Book) (int64, error) {
	var id int64
	err := tx.QueryRow(saveBookSQL, b.Path, b.Title, b.Author, b.Description,
		normalize.CategoryLabel(b.Category), normalize.CategoryLabel(b.Subcategory), b.Series, b.SeriesIndex, b.ModTime, b.RelPath).Scan(&id)
	if err != nil {
		return 0, err
	}
	return id, nil
}

// AdvanceBookModTime records a book's new file time after an in-place write
// that changed nothing gopds indexes (the EPUB damage repair), so the next
// scan does not re-read it. A re-read would re-score the book and replace
// its review flags, dropping a held proposal's needs_review marker.
func (db *DB) AdvanceBookModTime(id int, modTime time.Time) error {
	_, err := db.conn.Exec(`UPDATE books SET mod_time = ? WHERE id = ?`, modTime, id)
	return err
}

func (db *DB) UpdateBookMetadata(id int, title, author, description string, modTime time.Time) error {
	query := `
	UPDATE books
	SET title = ?, author = ?, description = ?, mod_time = ?
	WHERE id = ?`
	_, err := db.conn.Exec(query, title, author, description, modTime, id)
	return err
}

// UpdateBookCategory records a book's category and subcategory. modTime
// should be the EPUB's new mod time so the next incremental scan does not
// re-read the file.
func (db *DB) UpdateBookCategory(id int, category, subcategory string, modTime time.Time) error {
	query := `
	UPDATE books
	SET category = ?, subcategory = ?, mod_time = ?
	WHERE id = ?`
	_, err := db.conn.Exec(query, normalize.CategoryLabel(category), normalize.CategoryLabel(subcategory), modTime, id)
	return err
}

// UpdateBookSeries records a book's series membership. modTime should be the
// EPUB's new mod time so the next incremental scan does not re-read the file.
func (db *DB) UpdateBookSeries(id int, series, seriesIndex string, modTime time.Time) error {
	query := `
	UPDATE books
	SET series = ?, series_index = ?, mod_time = ?
	WHERE id = ?`
	_, err := db.conn.Exec(query, series, seriesIndex, modTime, id)
	return err
}

func (db *DB) UpdateBookPath(id int, path string) error {
	query := `
	UPDATE books
	SET path = ?
	WHERE id = ?`
	_, err := db.conn.Exec(query, path, id)
	return err
}

// BookPathIndex is one book's id and recorded paths, read once so a scan can
// recognise a file that moved without a query per book.
type BookPathIndex struct {
	ID      int
	Path    string
	RelPath string
}

// AllBookPaths lists every book's id, path and relative path. A scan reads it
// once: the alternative is a full-table lookup for every new file, and a first
// scan of a large library is nothing but new files.
func (db *DB) AllBookPaths() ([]BookPathIndex, error) {
	rows, err := db.conn.Query(`SELECT id, path, coalesce(rel_path,'') FROM books`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BookPathIndex{}
	for rows.Next() {
		var r BookPathIndex
		if err := rows.Scan(&r.ID, &r.Path, &r.RelPath); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RelinkMovedBookTx points an existing row at newPath when the library has
// been mounted somewhere else: a row with the same relative path whose old
// file no longer exists is the same book. Keeping the row keeps its id, and
// with it the review state, locks, cached cover and download links. It
// reports whether a row was relinked.
func (db *DB) RelinkMovedBookTx(tx *sql.Tx, relPath, newPath string) (bool, error) {
	if relPath == "" {
		return false, nil
	}
	var exists int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM books WHERE path = ?`, newPath).Scan(&exists); err != nil || exists > 0 {
		return false, err
	}
	rows, err := tx.Query(`SELECT id, path FROM books WHERE rel_path = ? ORDER BY id`, relPath)
	if err != nil {
		return false, err
	}
	type candidate struct {
		id   int
		path string
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.path); err != nil {
			rows.Close()
			return false, err
		}
		candidates = append(candidates, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	for _, c := range candidates {
		// A file still present at the old path is a different copy, not a move.
		if _, err := os.Stat(c.path); err == nil {
			continue
		}
		if _, err := tx.Exec(`UPDATE books SET path = ? WHERE id = ?`, newPath, c.id); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// RelinkRenamedBookTx repoints an existing row onto a new path and relative
// path.
//
// RelinkMovedBookTx keys on rel_path, which identifies the same file under a
// new mount point. A rename changes rel_path itself, so that lookup finds
// nothing and the book is re-inserted under a fresh id -- cutting loose the
// review state, lock and download links that key off the old one. This is how a
// caller that KNOWS two paths are the same book says so.
func (db *DB) RelinkRenamedBookTx(tx *sql.Tx, id int, newPath, newRelPath string) error {
	_, err := tx.Exec(`UPDATE books SET path = ?, rel_path = ? WHERE id = ?`, newPath, newRelPath, id)
	return err
}

// BookIDByRelPathTx looks a book up by relative path inside a transaction.
func (db *DB) BookIDByRelPathTx(tx *sql.Tx, relPath string) (int, bool, error) {
	if strings.TrimSpace(relPath) == "" {
		return 0, false, nil
	}
	var id int
	err := tx.QueryRow(`SELECT id FROM books WHERE rel_path = ? ORDER BY id LIMIT 1`, relPath).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return id, true, nil
}

// BackfillRelPathsTx records relative paths for rows saved before rel_path
// existed, so they can be relinked if the library later moves.
func (db *DB) BackfillRelPathsTx(tx *sql.Tx, root string) error {
	rows, err := tx.Query(`SELECT id, path FROM books WHERE rel_path IS NULL OR rel_path = ''`)
	if err != nil {
		return err
	}
	updates := map[int]string{}
	for rows.Next() {
		var id int
		var path string
		if err := rows.Scan(&id, &path); err != nil {
			rows.Close()
			return err
		}
		if rel, ok := RelativeLibraryPath(root, path); ok {
			updates[id] = rel
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for id, rel := range updates {
		if _, err := tx.Exec(`UPDATE books SET rel_path = ? WHERE id = ?`, rel, id); err != nil {
			return err
		}
	}
	return nil
}

// RelativeLibraryPath returns path relative to root in slash form, or false
// when path is not inside root.
func RelativeLibraryPath(root, path string) (string, bool) {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// MarkAllForRescan makes the next scan re-read every file, as a rebuild
// should, without dropping rows: book ids, and everything keyed by them,
// stay put.
func (db *DB) MarkAllForRescan() error {
	_, err := db.conn.Exec(`UPDATE books SET mod_time = ?`, time.Time{})
	return err
}

// PruneMissingBooks deletes books whose files were not seen by the last full
// scan, along with their quality records. It refuses an empty keep set: a
// scan that found nothing more likely means an unmounted library than an
// empty one.
func (db *DB) PruneMissingBooks(seen map[string]struct{}) (int, error) {
	if len(seen) == 0 {
		return 0, errors.New("scan found no books; refusing to prune the whole library")
	}
	rows, err := db.conn.Query(`SELECT id, path FROM books`)
	if err != nil {
		return 0, err
	}
	var gone []int
	for rows.Next() {
		var id int
		var path string
		if err := rows.Scan(&id, &path); err != nil {
			rows.Close()
			return 0, err
		}
		if _, ok := seen[path]; !ok {
			gone = append(gone, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	tx, err := db.conn.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	for _, id := range gone {
		if err := deleteBookRowsTx(tx, id); err != nil {
			return 0, err
		}
	}
	return len(gone), tx.Commit()
}

// deleteBookRowsTx removes a book and everything keyed to its id. Kept in one
// place because a new table keyed on book_id is easy to add and easy to forget
// here, and the symptom -- rows orphaned against a book that no longer exists
// -- is silent.
func deleteBookRowsTx(tx *sql.Tx, id int) error {
	for _, stmt := range []string{
		`DELETE FROM enrich_proposals WHERE book_id = ?`,
		`DELETE FROM book_enrichment WHERE book_id = ?`,
		`DELETE FROM books WHERE id = ?`,
	} {
		if _, err := tx.Exec(stmt, id); err != nil {
			return err
		}
	}
	return nil
}

// DeleteBookTx removes a book and its dependent rows inside a caller's
// transaction, so a targeted index can index and delete atomically.
func (db *DB) DeleteBookTx(tx *sql.Tx, id int) error { return deleteBookRowsTx(tx, id) }

// FindBookByRelPath locates a book by its library-relative path.
//
// This is how a deletion is resolved: the file is gone by the time we hear
// about it, so there is nothing on disk to match and the stored relative path
// is the only handle left.
func (db *DB) FindBookByRelPath(relPath string) (int, string, bool, error) {
	relPath = strings.TrimSpace(relPath)
	if relPath == "" {
		return 0, "", false, nil
	}
	var id int
	var path string
	err := db.conn.QueryRow(
		`SELECT id, path FROM books WHERE rel_path = ? ORDER BY id LIMIT 1`, relPath,
	).Scan(&id, &path)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", false, nil
	}
	if err != nil {
		return 0, "", false, err
	}
	return id, path, true, nil
}

// DeleteBookByID removes a single book and its dependent rows.
func (db *DB) DeleteBookByID(id int) error {
	tx, err := db.conn.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := deleteBookRowsTx(tx, id); err != nil {
		return err
	}
	return tx.Commit()
}

// GetAllBooks retrieves every book stored in the database.
func (db *DB) GetAllBooks() ([]Book, error) {
	query := "SELECT id, path, title, author, description, category, subcategory, coalesce(series,''), coalesce(series_index,''), mod_time FROM books"
	rows, err := db.conn.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var books []Book
	for rows.Next() {
		var b Book
		err := rows.Scan(&b.ID, &b.Path, &b.Title, &b.Author, &b.Description, &b.Category, &b.Subcategory, &b.Series, &b.SeriesIndex, &b.ModTime)
		if err != nil {
			return nil, err
		}
		books = append(books, b)
	}
	return books, nil
}

func (db *DB) GetBookByID(id string) (*Book, error) {
	var b Book
	query := "SELECT id, path, title, author, description, category, subcategory, coalesce(series,''), coalesce(series_index,''), mod_time FROM books WHERE id = ?"
	err := db.conn.QueryRow(query, id).Scan(&b.ID, &b.Path, &b.Title, &b.Author, &b.Description, &b.Category, &b.Subcategory, &b.Series, &b.SeriesIndex, &b.ModTime)
	if err != nil {
		return nil, err
	}
	return &b, nil
}

func ensureBooksColumns(db *sql.DB) error {
	rows, err := db.Query("PRAGMA table_info(books)")
	if err != nil {
		return err
	}
	defer rows.Close()

	existing := map[string]struct{}{}
	for rows.Next() {
		var cid int
		var name string
		var ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return err
		}
		existing[strings.ToLower(strings.TrimSpace(name))] = struct{}{}
	}

	if _, ok := existing["category"]; !ok {
		if _, err := db.Exec("ALTER TABLE books ADD COLUMN category TEXT"); err != nil {
			return err
		}
	}
	if _, ok := existing["subcategory"]; !ok {
		if _, err := db.Exec("ALTER TABLE books ADD COLUMN subcategory TEXT"); err != nil {
			return err
		}
	}
	if _, ok := existing["series"]; !ok {
		if _, err := db.Exec("ALTER TABLE books ADD COLUMN series TEXT"); err != nil {
			return err
		}
	}
	if _, ok := existing["series_index"]; !ok {
		if _, err := db.Exec("ALTER TABLE books ADD COLUMN series_index TEXT"); err != nil {
			return err
		}
	}
	if _, ok := existing["rel_path"]; !ok {
		if _, err := db.Exec("ALTER TABLE books ADD COLUMN rel_path TEXT"); err != nil {
			return err
		}
	}
	if _, err := db.Exec("CREATE INDEX IF NOT EXISTS idx_books_rel_path ON books(rel_path)"); err != nil {
		return err
	}
	return nil
}

// ensureEnrichmentColumns adds attempted_at to existing databases. It records
// when a book was last looked up upstream, so a sweep can skip books it has
// already tried instead of re-querying the same worst-scoring rows -- and
// burning upstream quota -- on every pass.
func ensureEnrichmentColumns(db *sql.DB) error {
	rows, err := db.Query("PRAGMA table_info(book_enrichment)")
	if err != nil {
		return err
	}
	defer rows.Close()

	existing := map[string]struct{}{}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return err
		}
		existing[strings.ToLower(strings.TrimSpace(name))] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	if _, ok := existing["attempted_at"]; !ok {
		if _, err := db.Exec("ALTER TABLE book_enrichment ADD COLUMN attempted_at DATETIME"); err != nil {
			return err
		}
	}
	return nil
}

const authorInitialExpr = `CASE
	WHEN trim(coalesce(author, '')) = '' THEN '#'
	WHEN upper(substr(trim(author), 1, 1)) GLOB '[A-Z]' THEN upper(substr(trim(author), 1, 1))
	ELSE '#'
END`

func (db *DB) CountBooksByAuthorRange(start, end string, includeOther bool) (int, error) {
	where := fmt.Sprintf("%s BETWEEN ? AND ?", authorInitialExpr)
	args := []any{start, end}
	if includeOther {
		where = fmt.Sprintf("(%s BETWEEN ? AND ? OR %s = ?)", authorInitialExpr, authorInitialExpr)
		args = append(args, "#")
	}

	query := fmt.Sprintf("SELECT COUNT(*) FROM books WHERE %s", where)
	var count int
	if err := db.conn.QueryRow(query, args...).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

func (db *DB) GetBooksByAuthorRange(start, end string, includeOther bool, limit, offset int) ([]Book, error) {
	where := fmt.Sprintf("%s BETWEEN ? AND ?", authorInitialExpr)
	args := []any{start, end}
	if includeOther {
		where = fmt.Sprintf("(%s BETWEEN ? AND ? OR %s = ?)", authorInitialExpr, authorInitialExpr)
		args = append(args, "#")
	}

	query := fmt.Sprintf(
		"SELECT id, path, title, author, description, category, subcategory, coalesce(series,''), coalesce(series_index,''), mod_time FROM books WHERE %s ORDER BY author COLLATE NOCASE, title COLLATE NOCASE, id LIMIT ? OFFSET ?",
		where,
	)
	args = append(args, limit, offset)

	rows, err := db.conn.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	books := make([]Book, 0, limit)
	for rows.Next() {
		var b Book
		if err := rows.Scan(&b.ID, &b.Path, &b.Title, &b.Author, &b.Description, &b.Category, &b.Subcategory, &b.Series, &b.SeriesIndex, &b.ModTime); err != nil {
			return nil, err
		}
		books = append(books, b)
	}
	return books, nil
}

func (db *DB) GetCategoryCounts() (map[string]int, error) {
	rows, err := db.conn.Query(`SELECT trim(coalesce(category,'')) AS c, COUNT(*) FROM books WHERE trim(coalesce(category,'')) != '' GROUP BY c ORDER BY c COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string]int{}
	for rows.Next() {
		var category string
		var count int
		if err := rows.Scan(&category, &count); err != nil {
			return nil, err
		}
		out[category] = count
	}
	return out, nil
}

func (db *DB) GetSubcategoryCounts(category string) (map[string]int, error) {
	rows, err := db.conn.Query(`SELECT trim(coalesce(subcategory,'')) AS s, COUNT(*) FROM books WHERE trim(coalesce(category,'')) = ? AND trim(coalesce(subcategory,'')) != '' GROUP BY s ORDER BY s COLLATE NOCASE`, strings.TrimSpace(category))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string]int{}
	for rows.Next() {
		var subcategory string
		var count int
		if err := rows.Scan(&subcategory, &count); err != nil {
			return nil, err
		}
		out[subcategory] = count
	}
	return out, nil
}

func (db *DB) CountBooksByCategory(category, subcategory string) (int, error) {
	category = strings.TrimSpace(category)
	subcategory = strings.TrimSpace(subcategory)
	var query string
	var args []any
	if subcategory == "" {
		query = `SELECT COUNT(*) FROM books WHERE trim(coalesce(category,'')) = ?`
		args = []any{category}
	} else {
		query = `SELECT COUNT(*) FROM books WHERE trim(coalesce(category,'')) = ? AND trim(coalesce(subcategory,'')) = ?`
		args = []any{category, subcategory}
	}

	var count int
	if err := db.conn.QueryRow(query, args...).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

func (db *DB) GetBooksByCategory(category, subcategory string, limit, offset int) ([]Book, error) {
	category = strings.TrimSpace(category)
	subcategory = strings.TrimSpace(subcategory)

	query := "SELECT id, path, title, author, description, category, subcategory, coalesce(series,''), coalesce(series_index,''), mod_time FROM books WHERE trim(coalesce(category,'')) = ?"
	args := []any{category}
	if subcategory != "" {
		query += " AND trim(coalesce(subcategory,'')) = ?"
		args = append(args, subcategory)
	}
	query += " ORDER BY author COLLATE NOCASE, title COLLATE NOCASE, id LIMIT ? OFFSET ?"
	args = append(args, limit, offset)

	rows, err := db.conn.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	books := make([]Book, 0, limit)
	for rows.Next() {
		var b Book
		if err := rows.Scan(&b.ID, &b.Path, &b.Title, &b.Author, &b.Description, &b.Category, &b.Subcategory, &b.Series, &b.SeriesIndex, &b.ModTime); err != nil {
			return nil, err
		}
		books = append(books, b)
	}
	return books, nil
}

func (db *DB) GetSeriesCounts() (map[string]int, error) {
	rows, err := db.conn.Query(`SELECT trim(coalesce(series,'')) AS s, COUNT(*) FROM books WHERE trim(coalesce(series,'')) != '' GROUP BY s ORDER BY s COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string]int{}
	for rows.Next() {
		var series string
		var count int
		if err := rows.Scan(&series, &count); err != nil {
			return nil, err
		}
		out[series] = count
	}
	return out, nil
}

func (db *DB) CountBooksBySeries(series string) (int, error) {
	series = strings.TrimSpace(series)
	query := `SELECT COUNT(*) FROM books WHERE trim(coalesce(series,'')) = ?`

	var count int
	if err := db.conn.QueryRow(query, series).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

func (db *DB) GetBooksBySeries(series string, limit, offset int) ([]Book, error) {
	series = strings.TrimSpace(series)

	query := "SELECT id, path, title, author, description, category, subcategory, coalesce(series,''), coalesce(series_index,''), mod_time FROM books WHERE trim(coalesce(series,'')) = ?"
	query += " ORDER BY CASE WHEN typeof(series_index) = 'text' AND series_index GLOB '[0-9]*' THEN CAST(series_index AS REAL) ELSE 999999 END, title COLLATE NOCASE LIMIT ? OFFSET ?"
	args := []any{series, limit, offset}

	rows, err := db.conn.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	books := make([]Book, 0, limit)
	for rows.Next() {
		var b Book
		if err := rows.Scan(&b.ID, &b.Path, &b.Title, &b.Author, &b.Description, &b.Category, &b.Subcategory, &b.Series, &b.SeriesIndex, &b.ModTime); err != nil {
			return nil, err
		}
		books = append(books, b)
	}
	return books, nil
}

// Enrichment is the quality/provenance record for one book.
type Enrichment struct {
	BookID      int       `json:"book_id"`
	Quality     int       `json:"quality"`
	ReviewFlags string    `json:"review_flags"`
	MetaSource  string    `json:"meta_source"`
	CoverSource string    `json:"cover_source"`
	Locked      bool      `json:"locked"`
	LastChecked time.Time `json:"last_checked"`
	// AttemptedAt is when an upstream lookup last ran for the book; zero if
	// never. Distinct from LastChecked, which every scan updates.
	AttemptedAt time.Time `json:"attempted_at"`
}

// SaveEnrichmentTx upserts a quality record. Rows the user has locked are left
// alone: a human decision always outranks an automated one.
func (db *DB) SaveEnrichmentTx(tx *sql.Tx, e Enrichment) error {
	_, err := tx.Exec(saveEnrichmentSQL, e.BookID, e.Quality, e.ReviewFlags,
		e.MetaSource, e.CoverSource, e.LastChecked)
	return err
}

// SetEnrichmentLocked marks a book as human-curated (or releases it).
func (db *DB) SetEnrichmentLocked(bookID int, locked bool) error {
	v := 0
	if locked {
		v = 1
	}
	_, err := db.conn.Exec(`
		INSERT INTO book_enrichment (book_id, locked) VALUES (?, ?)
		ON CONFLICT(book_id) DO UPDATE SET locked=excluded.locked`, bookID, v)
	return err
}

// QualitySummary is an aggregate view of library health.
type QualitySummary struct {
	Total       int            `json:"total"`
	Scored      int            `json:"scored"`
	Unscored    int            `json:"unscored"`
	AvgQuality  float64        `json:"avg_quality"`
	Locked      int            `json:"locked"`
	FlagCounts  map[string]int `json:"flag_counts"`
	NeedsReview int            `json:"needs_review"`
}

func (db *DB) GetQualitySummary() (*QualitySummary, error) {
	out := &QualitySummary{FlagCounts: map[string]int{}}

	if err := db.conn.QueryRow(`SELECT COUNT(*) FROM books`).Scan(&out.Total); err != nil {
		return nil, err
	}

	var avg sql.NullFloat64
	if err := db.conn.QueryRow(
		`SELECT COUNT(*), AVG(quality) FROM book_enrichment`,
	).Scan(&out.Scored, &avg); err != nil {
		return nil, err
	}
	// AVG is over scored books only; an unscored library must not report 0/100
	// as though every book were terrible.
	if avg.Valid {
		out.AvgQuality = avg.Float64
	}

	if err := db.conn.QueryRow(
		`SELECT COUNT(*) FROM book_enrichment WHERE locked = 1`).Scan(&out.Locked); err != nil {
		return nil, err
	}

	// Books with no enrichment row have never been scored. This is the normal
	// state after upgrading an existing library: the incremental scan skips
	// unchanged files, so nothing gets scored until a full rebuild runs.
	if err := db.conn.QueryRow(`
		SELECT COUNT(*) FROM books b
		LEFT JOIN book_enrichment e ON e.book_id = b.id
		WHERE e.book_id IS NULL`).Scan(&out.Unscored); err != nil {
		return nil, err
	}

	rows, err := db.conn.Query(
		`SELECT review_flags FROM book_enrichment WHERE trim(review_flags) != ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var flags string
		if err := rows.Scan(&flags); err != nil {
			return nil, err
		}
		out.NeedsReview++
		for _, f := range strings.Split(flags, ",") {
			if f = strings.TrimSpace(f); f != "" {
				out.FlagCounts[f]++
			}
		}
	}
	return out, rows.Err()
}

// GetBooksNeedingWork returns the lowest-quality unlocked books first, which is
// the work queue later enrichment tiers consume.
//
// Only scored books are returned. An unscored book has no enrichment row, and
// coalescing its quality to 0 would rank it alongside genuinely bad books --
// so before a scan has scored the library this degenerates into plain book-id
// order, silently processing arbitrary books instead of the worst ones.
// skipAttemptedSince excludes books looked up upstream more recently than the
// given cutoff; a zero cutoff keeps every book. offset pages deeper into the
// same ordering so a caller can sweep past books that cannot be improved
// rather than re-requesting the same head of the queue forever.
func (db *DB) GetBooksNeedingWork(limit, offset int, skipAttemptedSince time.Time) ([]Book, error) {
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}

	where := "e.locked = 0"
	args := []any{}
	if !skipAttemptedSince.IsZero() {
		where += " AND (e.attempted_at IS NULL OR e.attempted_at < ?)"
		args = append(args, skipAttemptedSince.UTC())
	}
	args = append(args, limit, offset)

	rows, err := db.conn.Query(`
		SELECT b.id, b.path, b.title, b.author, b.description, b.category, b.subcategory,
		       coalesce(b.series,''), coalesce(b.series_index,''), b.mod_time
		FROM books b
		JOIN book_enrichment e ON e.book_id = b.id
		WHERE `+where+`
		ORDER BY e.quality ASC, b.id ASC
		LIMIT ? OFFSET ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	books := make([]Book, 0, limit)
	for rows.Next() {
		var b Book
		if err := rows.Scan(&b.ID, &b.Path, &b.Title, &b.Author, &b.Description,
			&b.Category, &b.Subcategory, &b.Series, &b.SeriesIndex, &b.ModTime); err != nil {
			return nil, err
		}
		books = append(books, b)
	}
	return books, rows.Err()
}

// MarkEnrichmentAttempted stamps a book as looked up, whether or not the
// lookup produced anything, so later sweeps can skip it.
func (db *DB) MarkEnrichmentAttempted(bookID int, when time.Time) error {
	_, err := db.conn.Exec(`
		INSERT INTO book_enrichment (book_id, attempted_at) VALUES (?, ?)
		ON CONFLICT(book_id) DO UPDATE SET attempted_at=excluded.attempted_at`,
		bookID, when.UTC())
	return err
}

// Proposal is an upstream suggestion for one metadata field of one book.
type Proposal struct {
	BookID     int        `json:"book_id"`
	Field      string     `json:"field"`
	Old        string     `json:"old"`
	New        string     `json:"new"`
	Source     string     `json:"source"`
	Confidence string     `json:"confidence"`
	ProposedAt time.Time  `json:"proposed_at"`
	AppliedAt  *time.Time `json:"applied_at"`
}

// SaveProposals records suggestions for a book, replacing any previous
// suggestion for the same field.
func (db *DB) SaveProposals(props []Proposal, when time.Time) error {
	if len(props) == 0 {
		return nil
	}
	tx, err := db.conn.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(saveProposalSQL)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, p := range props {
		if _, err := stmt.Exec(p.BookID, p.Field, p.Old, p.New, p.Source, p.Confidence, when.UTC()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// GetProposals returns stored suggestions for one book. When pendingOnly is
// set, suggestions already written to the file are omitted.
func (db *DB) GetProposals(bookID int, pendingOnly bool) ([]Proposal, error) {
	q := `SELECT book_id, field, old_value, new_value, source, confidence,
	             proposed_at, applied_at
	      FROM enrich_proposals WHERE book_id = ?`
	if pendingOnly {
		q += " AND applied_at IS NULL"
	}
	q += " ORDER BY field"
	return db.scanProposals(q, bookID)
}

// GetPendingProposals returns unapplied suggestions across the library,
// optionally restricted to one field and one confidence level.
func (db *DB) GetPendingProposals(field, confidence string, limit, offset int) ([]Proposal, error) {
	if limit <= 0 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}
	q := `SELECT book_id, field, old_value, new_value, source, confidence,
	             proposed_at, applied_at
	      FROM enrich_proposals WHERE applied_at IS NULL`
	args := []any{}
	if strings.TrimSpace(field) != "" {
		q += " AND field = ?"
		args = append(args, strings.TrimSpace(field))
	}
	if strings.TrimSpace(confidence) != "" {
		q += " AND confidence = ?"
		args = append(args, strings.TrimSpace(confidence))
	}
	q += " ORDER BY book_id, field LIMIT ? OFFSET ?"
	args = append(args, limit, offset)
	return db.scanProposals(q, args...)
}

func (db *DB) scanProposals(q string, args ...any) ([]Proposal, error) {
	rows, err := db.conn.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Proposal{}
	for rows.Next() {
		var p Proposal
		var proposed, applied sql.NullTime
		if err := rows.Scan(&p.BookID, &p.Field, &p.Old, &p.New, &p.Source,
			&p.Confidence, &proposed, &applied); err != nil {
			return nil, err
		}
		if proposed.Valid {
			p.ProposedAt = proposed.Time
		}
		if applied.Valid {
			t := applied.Time
			p.AppliedAt = &t
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// MarkProposalsApplied stamps the named fields of a book as written.
func (db *DB) MarkProposalsApplied(bookID int, fields []string, when time.Time) error {
	if len(fields) == 0 {
		return nil
	}
	tx, err := db.conn.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, f := range fields {
		if _, err := tx.Exec(`UPDATE enrich_proposals SET applied_at = ? WHERE book_id = ? AND field = ?`,
			when.UTC(), bookID, f); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// CountPendingProposals summarises outstanding suggestions by field.
func (db *DB) CountPendingProposals() (map[string]int, int, error) {
	rows, err := db.conn.Query(`SELECT field, COUNT(*) FROM enrich_proposals
	                            WHERE applied_at IS NULL GROUP BY field`)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	byField := map[string]int{}
	total := 0
	for rows.Next() {
		var f string
		var n int
		if err := rows.Scan(&f, &n); err != nil {
			return nil, 0, err
		}
		byField[f] = n
		total += n
	}
	return byField, total, rows.Err()
}

// SetEnrichmentReview records that a book needs human review, without
// disturbing its quality score or locked state.
func (db *DB) SetEnrichmentReview(bookID int, flag string) error {
	_, err := db.conn.Exec(`
		INSERT INTO book_enrichment (book_id, review_flags) VALUES (?, ?)
		ON CONFLICT(book_id) DO UPDATE SET review_flags=excluded.review_flags
		WHERE book_enrichment.locked = 0`, bookID, flag)
	return err
}

// ReviewItem is a book plus the quality record explaining why it needs work.
type ReviewItem struct {
	Book        Book   `json:"book"`
	Quality     int    `json:"quality"`
	ReviewFlags string `json:"review_flags"`
	Locked      bool   `json:"locked"`
}

// GetReviewQueue returns books needing human attention, worst score first.
// Locked books are excluded: the user has already ruled on them.
func (db *DB) GetReviewQueue(flag string, limit, offset int) ([]ReviewItem, int, error) {
	if limit <= 0 {
		limit = 25
	}
	where := "coalesce(e.locked,0) = 0 AND trim(coalesce(e.review_flags,'')) != ''"
	args := []any{}
	if f := strings.TrimSpace(flag); f != "" {
		where += " AND ',' || e.review_flags || ',' LIKE ?"
		args = append(args, "%,"+f+",%")
	}

	var total int
	countQ := "SELECT COUNT(*) FROM books b JOIN book_enrichment e ON e.book_id = b.id WHERE " + where
	if err := db.conn.QueryRow(countQ, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	q := `SELECT b.id, b.path, b.title, b.author, b.description, b.category, b.subcategory,
	             coalesce(b.series,''), coalesce(b.series_index,''),
	             b.mod_time, e.quality, coalesce(e.review_flags,''), coalesce(e.locked,0)
	      FROM books b JOIN book_enrichment e ON e.book_id = b.id
	      WHERE ` + where + `
	      ORDER BY e.quality ASC, b.id ASC LIMIT ? OFFSET ?`
	args = append(args, limit, offset)

	rows, err := db.conn.Query(q, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	out := make([]ReviewItem, 0, limit)
	for rows.Next() {
		var it ReviewItem
		var locked int
		if err := rows.Scan(&it.Book.ID, &it.Book.Path, &it.Book.Title, &it.Book.Author,
			&it.Book.Description, &it.Book.Category, &it.Book.Subcategory,
			&it.Book.Series, &it.Book.SeriesIndex, &it.Book.ModTime,
			&it.Quality, &it.ReviewFlags, &locked); err != nil {
			return nil, 0, err
		}
		it.Locked = locked == 1
		out = append(out, it)
	}
	return out, total, rows.Err()
}

// ClearEnrichmentReview removes review flags for a book, marking it resolved.
func (db *DB) ClearEnrichmentReview(bookID int) error {
	_, err := db.conn.Exec(
		`UPDATE book_enrichment SET review_flags='' WHERE book_id = ?`, bookID)
	return err
}

// SaveEnrichmentScore updates a book's quality score and review flags outside
// of a scan transaction. Locked books are left untouched.
func (db *DB) SaveEnrichmentScore(bookID int, quality int, flags string) error {
	_, err := db.conn.Exec(saveEnrichmentSQL, bookID, quality, flags,
		"epub", "epub", time.Now().UTC())
	return err
}

// GetEnrichment returns a book's quality record, or nil when it has never
// been scored.
func (db *DB) GetEnrichment(bookID int) (*Enrichment, error) {
	var e Enrichment
	var locked int
	var lastChecked, attemptedAt sql.NullTime
	err := db.conn.QueryRow(`
		SELECT book_id, quality, review_flags, meta_source, cover_source, locked, last_checked, attempted_at
		FROM book_enrichment WHERE book_id = ?`, bookID).
		Scan(&e.BookID, &e.Quality, &e.ReviewFlags, &e.MetaSource, &e.CoverSource,
			&locked, &lastChecked, &attemptedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	e.Locked = locked == 1
	if lastChecked.Valid {
		e.LastChecked = lastChecked.Time
	}
	if attemptedAt.Valid {
		e.AttemptedAt = attemptedAt.Time
	}
	return &e, nil
}
