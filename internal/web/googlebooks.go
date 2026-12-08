// SPDX-License-Identifier: MIT

package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// googleBooksEndpoint is a variable so tests can point it at a local server.
var googleBooksEndpoint = "https://www.googleapis.com/books/v1/volumes"

// googleBooksShortPause is how long lookups stop after a rate-limit response
// that is not a daily quota and carries no Retry-After.
const googleBooksShortPause = time.Minute

// googleBooksRateGate is the shared rate gate configured with Google's
// quirks: quota refusals arrive as 429 today but historically also as 403 with
// a marker in the body, and a daily quota resets at midnight Pacific rather
// than after an interval.
func newGoogleBooksGate(now func() time.Time) *rateGate {
	return &rateGate{
		nowFn:  now,
		Source: "Google Books",
		isLimited: func(upstream *upstreamError) (bool, string) {
			if upstream.isGoogleQuotaError() {
				return true, upstream.googleMessage()
			}
			return false, ""
		},
		resumeAt: func(now time.Time, upstream *upstreamError, reason string) (time.Time, bool) {
			// Daily quotas reset at midnight Pacific; waiting a plain interval
			// would just burn the next request.
			if strings.Contains(strings.ToLower(reason), "per day") {
				if loc, err := time.LoadLocation("America/Los_Angeles"); err == nil {
					local := now.In(loc)
					return time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, loc), true
				}
				return now.Add(time.Hour), true
			}
			if upstream != nil && upstream.RetryAfter > 0 {
				return now.Add(upstream.RetryAfter), true
			}
			return time.Time{}, false
		},
	}
}

// googleBooks is the name the rest of the package uses for notices.
var googleBooks = newGoogleBooksGate(nil)

// fetchGoogleBooksVolumes runs one volumes query, honouring the pause gate and
// the optional GOOGLE_BOOKS_API_KEY.
func fetchGoogleBooksVolumes(client *http.Client, query string, maxResults int, target *googleBooksResponse) error {
	endpoint := googleBooksEndpoint + "?maxResults=" + strconv.Itoa(maxResults) + "&q=" + url.QueryEscape(query)
	var headers map[string]string
	// The key travels in a header rather than the query string so it cannot
	// end up in logged URLs.
	if key := strings.TrimSpace(os.Getenv("GOOGLE_BOOKS_API_KEY")); key != "" {
		headers = map[string]string{"X-Goog-Api-Key": key}
	}
	return googleBooks.guard(func() error {
		return fetchJSONWithHeaders(client, endpoint, headers, target)
	})
}

// isGoogleQuotaError reports whether Google refused the request for quota or
// rate reasons. Those are 429 today, but have historically also been 403.
func (e *upstreamError) isGoogleQuotaError() bool {
	if e.Status == http.StatusTooManyRequests {
		return true
	}
	if e.Status != http.StatusForbidden {
		return false
	}
	body := strings.ToLower(e.Body)
	for _, marker := range []string{"ratelimitexceeded", "dailylimitexceeded", "quotaexceeded", "resource_exhausted"} {
		if strings.Contains(body, marker) {
			return true
		}
	}
	return false
}

// googleMessage extracts error.message from a Google API error body, falling
// back to the status when the body is not the expected JSON.
func (e *upstreamError) googleMessage() string {
	var decoded struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(e.Body), &decoded); err == nil {
		if msg := strings.TrimSpace(decoded.Error.Message); msg != "" {
			return msg
		}
	}
	return fmt.Sprintf("upstream returned %d", e.Status)
}
