// SPDX-License-Identifier: MIT

package web

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ab0oo/gopds/internal/normalize"
)

func testGate(now *time.Time) *rateGate {
	return &rateGate{Source: "Test Source", nowFn: func() time.Time { return *now }}
}

// A 429 without a Retry-After escalates: repeated refusals must not keep
// retrying on the same short interval, which is what gets a client banned.
func TestRateGateEscalatesWithoutRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	g := testGate(&now)
	limit := &upstreamError{Status: http.StatusTooManyRequests}

	var waits []time.Duration
	for i := 0; i < 5; i++ {
		_ = g.pause(limit, "")
		waits = append(waits, g.PausedUntil().Sub(now))
		// Move past the pause so the next strike is consecutive, not ignored.
		now = g.PausedUntil().Add(time.Second)
	}

	want := []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, rateMaxPause}
	for i, w := range want {
		if waits[i] != w {
			t.Errorf("strike %d paused %s, want %s", i+1, waits[i], w)
		}
	}
}

// A Retry-After we were given always wins over our own backoff.
func TestRateGateHonoursRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	g := testGate(&now)
	_ = g.pause(&upstreamError{Status: http.StatusTooManyRequests, RetryAfter: 45 * time.Second}, "")
	if got := g.PausedUntil().Sub(now); got != 45*time.Second {
		t.Errorf("paused %s, want 45s", got)
	}
}

// Strikes decay, so yesterday's limiting does not escalate today's first retry.
func TestRateGateStrikesDecayAfterQuietPeriod(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	g := testGate(&now)
	limit := &upstreamError{Status: http.StatusTooManyRequests}

	_ = g.pause(limit, "")
	_ = g.pause(limit, "")
	now = now.Add(rateStrikeDecay + time.Minute) // behaved for a while
	_ = g.pause(limit, "")
	if got := g.PausedUntil().Sub(now); got != rateDefaultPause {
		t.Errorf("after decay paused %s, want the base %s", got, rateDefaultPause)
	}
}

// While paused, no request is sent at all.
func TestRateGateSendsNothingWhilePaused(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	g := testGate(&now)
	var out map[string]any
	for i := 0; i < 4; i++ {
		err := g.guard(func() error { return fetchJSON(http.DefaultClient, srv.URL, &out) })
		if !isRatePaused(err) {
			t.Fatalf("call %d: got %v, want a rate pause", i, err)
		}
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("upstream hit %d times, want 1: the gate must stop sending", got)
	}
}

// Non-rate errors must not pause the source.
func TestRateGateIgnoresOtherErrors(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	g := testGate(&now)
	var out map[string]any
	err := g.guard(func() error { return fetchJSON(http.DefaultClient, srv.URL, &out) })
	if err == nil || isRatePaused(err) {
		t.Fatalf("got %v, want a plain upstream error", err)
	}
	if !g.PausedUntil().IsZero() {
		t.Error("a 500 must not pause the source")
	}
}

// Every source reports itself, so the user is told which upstream is limiting.
func TestRateNoticesNameTheSource(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	prev := openLibraryGate
	openLibraryGate = &rateGate{Source: "Open Library", nowFn: func() time.Time { return now }}
	t.Cleanup(func() { openLibraryGate = prev })

	if len(rateNotices()) != 0 {
		t.Fatal("expected no notices before any limiting")
	}
	_ = openLibraryGate.pause(&upstreamError{Status: http.StatusTooManyRequests, RetryAfter: time.Minute}, "")

	notices := rateNotices()
	if len(notices) != 1 {
		t.Fatalf("got %d notices, want 1", len(notices))
	}
	if notices[0].Source != "Open Library" {
		t.Errorf("source = %q", notices[0].Source)
	}
	if notices[0].RetryAfterS != 60 {
		t.Errorf("retry_after_seconds = %d, want 60", notices[0].RetryAfterS)
	}
	if !strings.Contains(rateNoticeText(), "Open Library") {
		t.Errorf("notice text does not name the source: %q", rateNoticeText())
	}
}

// writeRatePaused answers 429 with a Retry-After and names the source, for any
// upstream rather than just Wikidata.
func TestWriteRatePausedForAnySource(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	prev := openLibraryGate
	openLibraryGate = &rateGate{Source: "Open Library", nowFn: func() time.Time { return now }}
	t.Cleanup(func() { openLibraryGate = prev })

	rec := httptest.NewRecorder()
	paused := &ratePausedError{Source: "Open Library", Until: now.Add(30*time.Second + time.Millisecond)}
	if !writeRatePaused(rec, paused) {
		t.Fatal("expected the response to be written")
	}
	if rec.Code != http.StatusTooManyRequests {
		t.Errorf("status %d, want 429", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "31" {
		t.Errorf("Retry-After %q, want 31", got)
	}
	if got := rec.Header().Get("X-RateLimit-Source"); got != "Open Library" {
		t.Errorf("X-RateLimit-Source %q", got)
	}
	if !strings.Contains(rec.Body.String(), "Open Library is limiting requests") {
		t.Errorf("body %q", rec.Body.String())
	}
}

func TestWriteRatePausedIgnoresOtherErrors(t *testing.T) {
	rec := httptest.NewRecorder()
	if writeRatePaused(rec, &upstreamError{Status: 500}) {
		t.Error("a 500 must not be reported as a rate pause")
	}
}

// A rate-limited cover host must be distinguishable from a book with no cover.
func TestRemoteImageReachableReportsRateLimit(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	prev := coverHostGate
	coverHostGate = &rateGate{Source: "Cover art hosts", nowFn: func() time.Time { return now }}
	t.Cleanup(func() { coverHostGate = prev })

	_ = coverHostGate.pause(&upstreamError{Status: http.StatusTooManyRequests, RetryAfter: time.Minute}, "")

	ok, err := remoteImageReachable(http.DefaultClient,
		"https://covers.openlibrary.org/b/isbn/9780441166602-L.jpg")
	if ok {
		t.Error("should not report reachable while paused")
	}
	if !isRatePaused(err) {
		t.Errorf("got err %v, want a rate pause so the caller can tell this from a 404", err)
	}
}

// The guarantee that matters most for a library-wide sweep: a book skipped
// because an upstream refused us must NOT be stamped as attempted. Stamping it
// would exclude it from the retry window for a week over a transient quota
// blip, quietly writing off however much of the library the limit covered.
func TestEnrichDoesNotStampAttemptedOnRateLimit(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	// Every metadata source refuses us.
	prevOL, prevGB := openLibraryGate, googleBooks
	openLibraryGate = &rateGate{Source: "Open Library", nowFn: func() time.Time { return now }}
	googleBooks = newGoogleBooksGate(func() time.Time { return now })
	t.Cleanup(func() { openLibraryGate, googleBooks = prevOL, prevGB })
	limit := &upstreamError{Status: http.StatusTooManyRequests, RetryAfter: time.Minute}
	_ = openLibraryGate.pause(limit, "")
	_ = googleBooks.pause(limit, "")

	db, id, _ := agentFixture(t, `<dc:title>Dream Park</dc:title><dc:creator>Larry Niven</dc:creator>`)
	if err := db.SaveEnrichmentScore(id, 10, "no_description"); err != nil {
		t.Fatal(err)
	}
	s := &Server{db: db}

	book, err := db.GetBookByID(itoa(id))
	if err != nil {
		t.Fatal(err)
	}
	s.enrichOneBook(http.DefaultClient, *book, false)

	// Still in the queue with a cutoff that would exclude anything stamped.
	books, err := db.GetBooksNeedingWork(10, 0, now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(books) != 1 {
		t.Fatalf("book was stamped as attempted after a rate limit; it would be "+
			"skipped for a week. queue size = %d, want 1", len(books))
	}

	if got := s.enrichState().status.RateLimited; got != 1 {
		t.Errorf("rate_limited = %d, want 1 (must not be counted as no_match)", got)
	}
	if got := s.enrichState().status.NoMatch; got != 0 {
		t.Errorf("no_match = %d, want 0: a refusal is not an absence", got)
	}
}

// A genuine no-match is still stamped, so unimprovable books drop out.
func TestEnrichStampsAttemptedOnRealNoMatch(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	prevOL, prevGB := openLibraryGate, googleBooks
	openLibraryGate = &rateGate{Source: "Open Library", nowFn: func() time.Time { return now }}
	googleBooks = newGoogleBooksGate(func() time.Time { return now })
	prevEndpoint, prevOLBase := googleBooksEndpoint, openLibraryBase
	// Both sources answer successfully with nothing. Both endpoints must be
	// stubbed: with only Google Books pointed at the stub this reached the real
	// openlibrary.org, and a 503 or a timeout there is inconclusive rather than
	// a no-match, so the test failed on upstream availability.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"numFound":0,"docs":[],"items":[]}`))
	}))
	googleBooksEndpoint, openLibraryBase = srv.URL, srv.URL
	t.Cleanup(func() {
		srv.Close()
		openLibraryGate, googleBooks, googleBooksEndpoint = prevOL, prevGB, prevEndpoint
		openLibraryBase = prevOLBase
	})

	db, id, _ := agentFixture(t, `<dc:title>Nonexistent</dc:title><dc:creator>Nobody</dc:creator>`)
	if err := db.SaveEnrichmentScore(id, 10, "no_description"); err != nil {
		t.Fatal(err)
	}
	s := &Server{db: db}
	book, err := db.GetBookByID(itoa(id))
	if err != nil {
		t.Fatal(err)
	}
	s.enrichOneBook(http.DefaultClient, *book, false)

	books, err := db.GetBooksNeedingWork(10, 0, now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(books) != 0 {
		t.Error("a real no-match should stamp attempted_at so the book drops out of later sweeps")
	}
}

func itoa(i int) string { return strconv.Itoa(i) }

// A timeout says nothing about the book, so it must not be recorded as a
// no-match and must not stamp attempted_at. Open Library answering in 8-24s
// against a 15s client budget is how this arises in practice.
func TestEnrichDoesNotStampAttemptedOnTimeout(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	prevOL, prevGB := openLibraryGate, googleBooks
	openLibraryGate = &rateGate{Source: "Open Library", nowFn: func() time.Time { return now }}
	googleBooks = newGoogleBooksGate(func() time.Time { return now })
	prevEndpoint := googleBooksEndpoint

	// Both upstreams hang past the client's patience.
	prevOLBase := openLibraryBase
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(2 * time.Second)
	}))
	googleBooksEndpoint = slow.URL
	openLibraryBase = slow.URL
	t.Setenv("ENRICH_HTTP_TIMEOUT_MS", "150")
	t.Cleanup(func() {
		slow.Close()
		openLibraryGate, googleBooks, googleBooksEndpoint = prevOL, prevGB, prevEndpoint
		openLibraryBase = prevOLBase
	})

	db, id, _ := agentFixture(t, `<dc:title>Dream Park</dc:title><dc:creator>Larry Niven</dc:creator>`)
	if err := db.SaveEnrichmentScore(id, 10, "no_description"); err != nil {
		t.Fatal(err)
	}
	s := &Server{db: db}
	book, err := db.GetBookByID(itoa(id))
	if err != nil {
		t.Fatal(err)
	}

	client := &http.Client{Timeout: 150 * time.Millisecond}
	s.enrichOneBook(client, *book, false)

	books, err := db.GetBooksNeedingWork(10, 0, now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(books) != 1 {
		t.Fatalf("book was stamped after a timeout; it would be skipped for a week. "+
			"queue size = %d, want 1", len(books))
	}
	st := s.enrichState().status
	if st.Unreachable != 1 {
		t.Errorf("upstream_errors = %d, want 1", st.Unreachable)
	}
	if st.NoMatch != 0 {
		t.Errorf("no_match = %d, want 0: a timeout is not an absence", st.NoMatch)
	}
}

func TestIsInconclusiveClassification(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"rate pause", &ratePausedError{Source: "Open Library"}, true},
		{"deadline", context.DeadlineExceeded, true},
		{"upstream 503", &upstreamError{Status: 503}, true},
		{"upstream 408", &upstreamError{Status: 408}, true},
		{"upstream 404", &upstreamError{Status: 404}, false},
		{"url error", &url.Error{Op: "Get", Err: context.DeadlineExceeded}, true},
		{"plain error", errors.New("bad json"), false},
	}
	for _, c := range cases {
		if got := isInconclusive(c.err); got != c.want {
			t.Errorf("%s: isInconclusive = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestEnrichHTTPTimeoutOverride(t *testing.T) {
	if got := enrichHTTPTimeout(); got != enrichLookupTimeout {
		t.Errorf("default = %s, want %s", got, enrichLookupTimeout)
	}
	t.Setenv("ENRICH_HTTP_TIMEOUT_MS", "45000")
	if got := enrichHTTPTimeout(); got != 45*time.Second {
		t.Errorf("override = %s, want 45s", got)
	}
}

// Google Books allows 1,000 queries a day and a full sweep of a few thousand
// books needs several times that, so it must only be consulted for books Open
// Library could not resolve -- and never after a match is already exact.
func TestBestCandidateStopsOnExactAndPrefersOpenLibrary(t *testing.T) {
	var olHits, gbHits atomic.Int32

	ol := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		olHits.Add(1)
		// An exact title+author match, which nothing later can beat.
		_, _ = w.Write([]byte(`{"numFound":1,"docs":[{"title":"Dream Park",
			"author_name":["Larry Niven"],"isbn":["9780441166602"]}]}`))
	}))
	gb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gbHits.Add(1)
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	prevOL, prevGB := openLibraryBase, googleBooksEndpoint
	openLibraryBase, googleBooksEndpoint = ol.URL, gb.URL
	t.Cleanup(func() {
		ol.Close()
		gb.Close()
		openLibraryBase, googleBooksEndpoint = prevOL, prevGB
	})

	s := &Server{}
	_, conf, err := s.bestCandidate(http.DefaultClient,
		normalize.MatchInput{Title: "Dream Park", Author: "Larry Niven"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if conf != normalize.ConfidenceExact {
		t.Fatalf("confidence = %v, want exact", conf)
	}
	if got := gbHits.Load(); got != 0 {
		t.Errorf("Google Books queried %d times; an exact Open Library match must "+
			"make it unnecessary", got)
	}
	if got := olHits.Load(); got == 0 {
		t.Error("Open Library was never asked")
	}
}

// Without an exact match, Google Books is still consulted.
func TestBestCandidateFallsThroughToGoogleBooks(t *testing.T) {
	var gbHits atomic.Int32
	ol := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"numFound":0,"docs":[]}`))
	}))
	gb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gbHits.Add(1)
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	prevOL, prevGB := openLibraryBase, googleBooksEndpoint
	openLibraryBase, googleBooksEndpoint = ol.URL, gb.URL
	t.Cleanup(func() {
		ol.Close()
		gb.Close()
		openLibraryBase, googleBooksEndpoint = prevOL, prevGB
	})

	s := &Server{}
	if _, _, err := s.bestCandidate(http.DefaultClient,
		normalize.MatchInput{Title: "Nonexistent", Author: "Nobody"}, ""); err != nil {
		t.Fatal(err)
	}
	if gbHits.Load() == 0 {
		t.Error("Google Books must still be tried when Open Library finds nothing")
	}
}
