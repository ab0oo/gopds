/* SPDX-License-Identifier: MIT */

package web

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// Wikipedia as a volume list.
//
// Wikidata knows the series but often only part of it. The Safehold item
// lists four volumes with ordinals; the series has ten, and a reader looking
// for "Safehold books in order" finds all ten in a search engine's first
// result -- because the Wikipedia article says so, in a section called
// Volumes, in order.
//
// Wikidata already links to that article, so this needs no new source and no
// credentials: the series item's enwiki sitelink leads straight to it.
//
// What this is NOT is authoritative. It reads a list out of prose formatting
// that varies by article, so the result is labelled as coming from Wikipedia
// and the proposal is reviewed before anything is written -- the same standing
// a series read from a filename gets.

var (
	wikipediaAPIBase = "https://en.wikipedia.org/w/api.php"

	// Book titles are italicised in Wikipedia's style, and a volume list is a
	// bullet or numbered list. Both the bare and the piped link form appear:
	//   * ''[[Off Armageddon Reef]]''
	//   * ''[[A Mighty Fortress (novel)|A Mighty Fortress]]''
	//   * ''Like a Mighty Army''
	// The captured title may contain a lone apostrophe -- "Hell's Foundations
	// Quiver" is a Safehold volume -- so it cannot be excluded from the
	// content. Italic markup is two or more quotes in a row, and a non-greedy
	// match stops at the first such run rather than at the apostrophe.
	wikiListItemRe = regexp.MustCompile(`(?m)^[*#]+\s*'{2,5}(.{2,160}?)'{2,5}`)
	wikiLinkRe     = regexp.MustCompile(`\[\[([^\]|]+)(?:\|([^\]]+))?\]\]`)

	// Sections that hold the volume list, most specific first.
	volumeSectionRe = regexp.MustCompile(`(?i)^(volumes?|books?|novels?|bibliograph|series|titles?|publications?)`)
)

type wikipediaSection struct {
	Index string `json:"index"`
	Line  string `json:"line"`
}

// wikipediaArticleFor returns the English Wikipedia article a Wikidata item
// links to, or "" when it links to none.
func wikipediaArticleFor(client *http.Client, qid string) (string, error) {
	if !wikidataIDRe.MatchString(qid) {
		return "", nil
	}
	endpoint := wikidataAPIBase + "?action=wbgetentities&format=json&props=sitelinks&ids=" + url.QueryEscape(qid)
	var res struct {
		Entities map[string]struct {
			Sitelinks map[string]struct {
				Title string `json:"title"`
			} `json:"sitelinks"`
		} `json:"entities"`
	}
	if err := fetchWikidataJSON(client, endpoint, &res); err != nil {
		return "", err
	}
	return strings.TrimSpace(res.Entities[qid].Sitelinks["enwiki"].Title), nil
}

// wikipediaSeriesVolumes reads an ordered list of volume titles out of an
// article, preferring a section that names itself as the volume list.
func wikipediaSeriesVolumes(client *http.Client, article string) ([]string, error) {
	if strings.TrimSpace(article) == "" {
		return nil, nil
	}

	sections, err := fetchWikipediaSections(client, article)
	if err != nil {
		return nil, err
	}
	// The named section first: an article's other lists -- awards, reviews,
	// see-also -- are also italicised bullets, and taking the whole article
	// mixes them in.
	for _, s := range sections {
		if !volumeSectionRe.MatchString(strings.TrimSpace(s.Line)) {
			continue
		}
		text, err := fetchWikipediaWikitext(client, article, s.Index)
		if err != nil {
			return nil, err
		}
		if titles := volumeTitlesFromWikitext(text); len(titles) >= 2 {
			return titles, nil
		}
	}
	// No such section: fall back to the article, which is how a short article
	// with an unlabelled list still works.
	text, err := fetchWikipediaWikitext(client, article, "")
	if err != nil {
		return nil, err
	}
	return volumeTitlesFromWikitext(text), nil
}

func fetchWikipediaSections(client *http.Client, article string) ([]wikipediaSection, error) {
	endpoint := wikipediaAPIBase + "?action=parse&format=json&prop=sections&page=" + url.QueryEscape(article)
	var res struct {
		Parse struct {
			Sections []wikipediaSection `json:"sections"`
		} `json:"parse"`
	}
	if err := fetchJSONWithUA(client, endpoint, &res); err != nil {
		return nil, err
	}
	return res.Parse.Sections, nil
}

func fetchWikipediaWikitext(client *http.Client, article, section string) (string, error) {
	endpoint := wikipediaAPIBase + "?action=parse&format=json&prop=wikitext&page=" + url.QueryEscape(article)
	if section != "" {
		endpoint += "&section=" + url.QueryEscape(section)
	}
	var res struct {
		Parse struct {
			Wikitext struct {
				Text string `json:"*"`
			} `json:"wikitext"`
		} `json:"parse"`
	}
	if err := fetchJSONWithUA(client, endpoint, &res); err != nil {
		return "", err
	}
	return res.Parse.Wikitext.Text, nil
}

// volumeTitlesFromWikitext pulls the italicised list items out, in order,
// taking a link's display text rather than its page name: the article links
// "A Mighty Fortress (novel)" and shows "A Mighty Fortress", and the book is
// called the latter.
func volumeTitlesFromWikitext(text string) []string {
	out := []string{}
	seen := map[string]struct{}{}
	for _, m := range wikiListItemRe.FindAllStringSubmatch(text, -1) {
		title := strings.TrimSpace(m[1])
		if link := wikiLinkRe.FindStringSubmatch(title); link != nil {
			if strings.TrimSpace(link[2]) != "" {
				title = strings.TrimSpace(link[2])
			} else {
				title = strings.TrimSpace(link[1])
			}
		}
		title = strings.TrimSpace(wikiLinkRe.ReplaceAllString(title, "$1"))
		title = strings.Trim(title, "'\" \t")
		if len(title) < 2 || strings.HasPrefix(title, "{{") {
			continue
		}
		key := strings.ToLower(title)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, title)
	}
	return out
}

// fetchWikipediaJSON reuses the Wikidata fetcher: same project, same
// User-Agent requirement, same rate-limit handling.
func fetchJSONWithUA(client *http.Client, endpoint string, into any) error {
	return fetchWikidataJSON(client, endpoint, into)
}
