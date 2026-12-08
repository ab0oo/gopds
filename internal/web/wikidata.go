// SPDX-License-Identifier: MIT

package web

import (
	"net/http"
	"regexp"
)

// wikidataRetryInRe reads the wait from the body of the query service's 429
// page ("Too Many Requests - Please retry in 120 seconds."), for when the
// Retry-After header is missing.
var wikidataRetryInRe = regexp.MustCompile(`(?i)retry in (\d+) seconds`)

// fetchWikidataJSON is fetchJSON for Wikidata endpoints, behind the shared
// rate gate. The query service bans clients that keep going after a 429, so
// while it is paused no request is sent at all.
func fetchWikidataJSON(client *http.Client, endpoint string, target interface{}) error {
	return wikidataGate.guard(func() error {
		return fetchJSON(client, endpoint, target)
	})
}

// writeWikidataPaused is retained for the Wikidata-specific handlers; rate
// pauses from every source are written the same way.
func writeWikidataPaused(w http.ResponseWriter, err error) bool {
	return writeRatePaused(w, err)
}
