// SPDX-License-Identifier: MIT

package web

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Every upstream we talk to can refuse us for rate reasons, and the polite
// response is the same each time: stop sending requests, wait at least as long
// as they asked, and tell the user why their lookup produced nothing. This file
// is that behaviour in one place.
//
// It matters more than it looks. A rate limit that is swallowed and reported as
// "no match" is indistinguishable from a book that genuinely is not in the
// upstream catalogue, so a library-wide pass during a quota blip silently marks
// thousands of books as hopeless -- and, because the sweep stamps every book it
// attempts, excludes them from the next week of retries.

const (
	// rateDefaultPause is used when an upstream says "slow down" without
	// saying for how long.
	rateDefaultPause = 2 * time.Minute
	// rateMaxPause caps the escalation. Long enough to stop hammering a
	// service that keeps refusing, short enough that a transient limit does
	// not take the feature out for the day.
	rateMaxPause = 30 * time.Minute
	// rateStrikeDecay forgets a strike once a source has behaved for a while,
	// so yesterday's limiting does not escalate today's first retry.
	rateStrikeDecay = time.Hour
)

// ratePausedError reports that an upstream asked us to slow down. Requests fail
// with it without being sent until Until.
type ratePausedError struct {
	Source string
	Until  time.Time
	Reason string
}

func (e *ratePausedError) Error() string {
	msg := fmt.Sprintf("%s is rate limiting lookups until %s",
		e.Source, e.Until.UTC().Format(time.RFC3339))
	if e.Reason != "" {
		msg += ": " + e.Reason
	}
	return msg
}

// RetryAfter is how long the caller should wait, never less than a second so a
// Retry-After header is always actionable.
func (e *ratePausedError) RetryAfter(now time.Time) time.Duration {
	d := e.Until.Sub(now)
	if d < time.Second {
		d = time.Second
	}
	return d
}

// rateGate remembers that one upstream refused us, and keeps us off it until
// the pause expires.
type rateGate struct {
	// Source is the name shown to users.
	Source string
	// retryFromBody recovers a wait from a non-standard error body, for
	// services that answer 429 without a Retry-After header.
	retryFromBody func(body string) time.Duration
	// resumeAt overrides the computed resume time, for quotas that reset on a
	// schedule rather than after an interval.
	resumeAt func(now time.Time, upstream *upstreamError, reason string) (time.Time, bool)
	// isLimited classifies a response as rate limiting. Defaults to plain 429.
	isLimited func(upstream *upstreamError) (bool, string)

	mu          sync.Mutex
	pausedUntil time.Time
	strikes     int
	lastStrike  time.Time
	nowFn       func() time.Time
}

func (g *rateGate) now() time.Time {
	if g.nowFn != nil {
		return g.nowFn()
	}
	return time.Now()
}

// check returns a *ratePausedError while this upstream is paused.
func (g *rateGate) check() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.pausedUntil.After(g.now()) {
		return &ratePausedError{Source: g.Source, Until: g.pausedUntil}
	}
	return nil
}

// PausedUntil reports when lookups resume, or the zero time when available.
func (g *rateGate) PausedUntil() time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.pausedUntil.After(g.now()) {
		return time.Time{}
	}
	return g.pausedUntil
}

// Notice is a short human-readable explanation, or "" when available.
func (g *rateGate) Notice() string {
	until := g.PausedUntil()
	if until.IsZero() {
		return ""
	}
	secs := int(math.Ceil(until.Sub(g.now()).Seconds()))
	return fmt.Sprintf("%s is rate limiting requests; lookups resume in %ds (%s).",
		g.Source, secs, until.UTC().Format("15:04:05 MST"))
}

// succeeded records a clean response, decaying the strike count so a source
// that has recovered starts from the bottom of the escalation again.
func (g *rateGate) succeeded() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.strikes > 0 && g.now().Sub(g.lastStrike) > rateStrikeDecay {
		g.strikes = 0
	}
}

// pause backs off this upstream and returns the error callers should see.
//
// A Retry-After we were given always wins -- arguing with it is what gets a
// client banned. Without one, the wait doubles per consecutive strike so we
// stop pestering a service that keeps refusing.
func (g *rateGate) pause(upstream *upstreamError, reason string) error {
	g.mu.Lock()
	now := g.now()

	if g.strikes > 0 && now.Sub(g.lastStrike) > rateStrikeDecay {
		g.strikes = 0
	}
	g.strikes++
	g.lastStrike = now

	var until time.Time
	if g.resumeAt != nil {
		if t, ok := g.resumeAt(now, upstream, reason); ok {
			until = t
		}
	}
	if until.IsZero() {
		wait := time.Duration(0)
		if upstream != nil {
			wait = upstream.RetryAfter
			if wait <= 0 && g.retryFromBody != nil {
				wait = g.retryFromBody(upstream.Body)
			}
		}
		if wait <= 0 {
			// Exponential: 2m, 4m, 8m, 16m, 30m (capped).
			backoff := rateDefaultPause << uint(g.strikes-1)
			if backoff <= 0 || backoff > rateMaxPause {
				backoff = rateMaxPause
			}
			wait = backoff
		}
		until = now.Add(wait)
	}

	extended := until.After(g.pausedUntil)
	if extended {
		g.pausedUntil = until
	}
	until = g.pausedUntil
	strikes := g.strikes
	g.mu.Unlock()

	if extended {
		log.Printf("%s rate limited (strike %d); pausing lookups until %s%s",
			g.Source, strikes, until.UTC().Format(time.RFC3339),
			map[bool]string{true: ": " + reason, false: ""}[reason != ""])
	}
	return &ratePausedError{Source: g.Source, Until: until, Reason: reason}
}

// classify reports whether an error is this upstream refusing us for rate
// reasons, and why.
func (g *rateGate) classify(err error) (*upstreamError, string, bool) {
	var upstream *upstreamError
	if !errors.As(err, &upstream) {
		return nil, "", false
	}
	if g.isLimited != nil {
		if limited, reason := g.isLimited(upstream); limited {
			return upstream, reason, true
		}
		return nil, "", false
	}
	if upstream.Status == http.StatusTooManyRequests {
		return upstream, upstream.shortBody(), true
	}
	return nil, "", false
}

// guard runs fetch behind the gate: refused while paused, backed off on a rate
// limit, strike count decayed on success.
func (g *rateGate) guard(fetch func() error) error {
	if err := g.check(); err != nil {
		return err
	}
	err := fetch()
	if upstream, reason, limited := g.classify(err); limited {
		return g.pause(upstream, reason)
	}
	if err == nil {
		g.succeeded()
	}
	return err
}

// ---------------------------------------------------------------- the gates

// wikidataRetryFromBody reads the wait out of the query service's 429 page
// ("Too Many Requests - Please retry in 120 seconds."), which arrives without
// a Retry-After header.
func wikidataRetryFromBody(body string) time.Duration {
	if m := wikidataRetryInRe.FindStringSubmatch(body); m != nil {
		if secs, err := strconv.Atoi(m[1]); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
	}
	return 0
}

func newWikidataGate(now func() time.Time) *rateGate {
	return &rateGate{Source: "Wikidata", retryFromBody: wikidataRetryFromBody, nowFn: now}
}

var (
	wikidataGate = newWikidataGate(nil)

	openLibraryGate = &rateGate{Source: "Open Library"}

	wikipediaGate = &rateGate{Source: "Wikipedia"}

	// Cover art comes from the same hosts as the metadata lookups but over
	// separate endpoints with their own limits, so it gets its own gate rather
	// than taking metadata lookups down with it.
	coverHostGate = &rateGate{Source: "Cover art hosts"}
)

// allRateGates is the set reported to users. googleBooksGate is declared in
// googlebooks.go, which owns its quota-specific classification.
func allRateGates() []*rateGate {
	return []*rateGate{wikidataGate, googleBooks, openLibraryGate, wikipediaGate, coverHostGate}
}

// rateNotice describes one paused upstream for an API response.
type rateNotice struct {
	Source      string `json:"source"`
	PausedUntil string `json:"paused_until"`
	RetryAfterS int    `json:"retry_after_seconds"`
	Notice      string `json:"notice"`
}

// rateNotices lists every upstream currently refusing us. An empty slice means
// everything is available.
func rateNotices() []rateNotice {
	out := []rateNotice{}
	for _, g := range allRateGates() {
		until := g.PausedUntil()
		if until.IsZero() {
			continue
		}
		secs := int(math.Ceil(until.Sub(g.now()).Seconds()))
		if secs < 1 {
			secs = 1
		}
		out = append(out, rateNotice{
			Source:      g.Source,
			PausedUntil: until.UTC().Format(time.RFC3339),
			RetryAfterS: secs,
			Notice:      g.Notice(),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Source < out[j].Source })
	return out
}

// rateNoticeText joins the active notices into one human sentence for the
// `notice` field older clients already read.
func rateNoticeText() string {
	notices := rateNotices()
	if len(notices) == 0 {
		return ""
	}
	msg := notices[0].Notice
	for _, n := range notices[1:] {
		msg += " " + n.Notice
	}
	return msg
}

// anyRateLimited reports whether every metadata upstream is currently refusing
// us, which is the point at which continuing a sweep is pure waste.
func allMetadataSourcesPaused() bool {
	return !openLibraryGate.PausedUntil().IsZero() &&
		!googleBooks.PausedUntil().IsZero()
}

// gateFor finds the gate behind a source name, so a pause is measured against
// the same clock that created it.
func gateFor(source string) *rateGate {
	for _, g := range allRateGates() {
		if g.Source == source {
			return g
		}
	}
	return nil
}

// writeRatePaused answers 429 with a Retry-After when err is a rate pause, so
// any caller -- browser or script -- learns why its lookup returned nothing.
// It reports whether it wrote the response.
func writeRatePaused(w http.ResponseWriter, err error) bool {
	var paused *ratePausedError
	if !errors.As(err, &paused) {
		return false
	}
	now := time.Now()
	if g := gateFor(paused.Source); g != nil {
		now = g.now()
	}
	secs := int(math.Ceil(paused.RetryAfter(now).Seconds()))
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	w.Header().Set("X-RateLimit-Source", paused.Source)
	msg := fmt.Sprintf("%s is limiting requests. Try again in %d seconds.", paused.Source, secs)
	if paused.Reason != "" {
		msg += " (" + paused.Reason + ")"
	}
	http.Error(w, msg, http.StatusTooManyRequests)
	return true
}

// shortBody trims an upstream body to something loggable.
func (e *upstreamError) shortBody() string {
	b := e.Body
	if len(b) > 160 {
		b = b[:160]
	}
	return b
}

// isRatePaused reports whether err is an upstream refusing us for rate
// reasons, from any source.
func isRatePaused(err error) bool {
	var paused *ratePausedError
	return errors.As(err, &paused)
}

// ratePausedSource names the upstream behind a rate pause, or "".
func ratePausedSource(err error) string {
	var paused *ratePausedError
	if errors.As(err, &paused) {
		return paused.Source
	}
	return ""
}

// fetchOpenLibraryJSON is fetchJSON for openlibrary.org, behind its gate.
// Open Library rate limits search in particular, and a swallowed 429 there is
// what makes an enrichment sweep report thousands of false "no match" results.
func fetchOpenLibraryJSON(client *http.Client, endpoint string, target interface{}) error {
	return openLibraryGate.guard(func() error {
		return fetchJSON(client, endpoint, target)
	})
}

// fetchWikipediaJSON is fetchJSON for the Wikipedia APIs, behind its gate.
func fetchWikipediaJSON(client *http.Client, endpoint string, target interface{}) error {
	return wikipediaGate.guard(func() error {
		return fetchJSON(client, endpoint, target)
	})
}

// A lookup can fail without telling us anything about the book: the request
// timed out, the connection dropped, or the upstream answered 5xx. Recording
// that as "not found" is the same mistake as recording a 429 that way, and it
// has the same consequence -- the book is written off and excluded from the
// retry window. Open Library degrading to 8-24s per query against a 15s client
// timeout is exactly how this shows up in practice.

// inconclusiveError marks a lookup whose failure says nothing about the book.
type inconclusiveError struct {
	Source string
	Err    error
}

func (e *inconclusiveError) Error() string {
	return fmt.Sprintf("%s was unreachable: %v", e.Source, e.Err)
}

func (e *inconclusiveError) Unwrap() error { return e.Err }

// isInconclusive reports whether an error means "we could not ask" rather than
// "the answer is no". Rate pauses count: they are the deliberate variety.
func isInconclusive(err error) bool {
	if err == nil {
		return false
	}
	if isRatePaused(err) {
		return true
	}
	var inc *inconclusiveError
	if errors.As(err, &inc) {
		return true
	}
	// A timeout, cancellation, or dropped connection.
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	// 5xx and 408 are the upstream failing, not answering.
	var upstream *upstreamError
	if errors.As(err, &upstream) {
		if upstream.Status >= 500 || upstream.Status == http.StatusRequestTimeout {
			return true
		}
	}
	return false
}

// describeInconclusive names the failure for a status message.
func describeInconclusive(err error) string {
	if src := ratePausedSource(err); src != "" {
		return src + " is rate limiting us"
	}
	var upstream *upstreamError
	if errors.As(err, &upstream) && upstream.Status >= 500 {
		return fmt.Sprintf("upstream returned %d", upstream.Status)
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "upstream timed out"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "upstream timed out"
	}
	return "upstream unreachable"
}

// enrichLookupTimeout is the default per-request budget for upstream lookups.
const enrichLookupTimeout = 15 * time.Second

// enrichHTTPTimeout is the per-request budget, overridable with
// ENRICH_HTTP_TIMEOUT_MS. Open Library has been seen answering in 8-24s, which
// exceeds the default and turns real matches into timeouts, so this is
// adjustable without a rebuild.
func enrichHTTPTimeout() time.Duration {
	if v := strings.TrimSpace(os.Getenv("ENRICH_HTTP_TIMEOUT_MS")); v != "" {
		if ms, err := strconv.Atoi(v); err == nil && ms > 0 {
			return time.Duration(ms) * time.Millisecond
		}
	}
	return enrichLookupTimeout
}

// openLibraryBase is a variable so tests can point lookups at a stub, the same
// way googleBooksEndpoint does. Hitting the real service from a test makes the
// test depend on an upstream's mood, which is precisely what this file exists
// to stop mattering.
var openLibraryBase = "https://openlibrary.org"
