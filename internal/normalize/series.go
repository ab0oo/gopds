/* SPDX-License-Identifier: MIT */

package normalize

import (
	"regexp"
	"strconv"
	"strings"
)

// Reading a series out of a book's own name.
//
// 2,654 books in a 3,840-book library have no series recorded, and Wikidata
// has nothing to say about most of them -- 31 of a 42-book sample came back
// empty, because the item or the series link simply is not there. But the
// names themselves often say it outright:
//
//	Joshua James - [Lucky's Marines 01] - Lucky Universe (epub)
//	Anne McCaffrey - Dragonquest - (Dragonriders of Pern - 2) - a captivating
//	J.R.R. Tolkien - The History of Middle-earth Vol-7- The Treason of Isengard
//	Zodiac Academy 6: Fated Throne
//
// This reads those, and deliberately refuses to read anything else. A wrong
// series written across a shelf is worse than no series, so every pattern here
// requires the name and the number to be structurally separated -- a bracket,
// a parenthesis with a delimiter, or an explicit "Book"/"Volume" keyword --
// and the bare-number form is held to the tightest bounds of all.
//
// What it must not do, from real names in that library:
//
//	Robert Conroy - 1920- America's Great War      -> no series ("1920" is the title)
//	Robert Conroy - Liberty 1784- The Second War   -> no series (1784 is a year)
//	Devon Monk - Stone Cold (161)                  -> no series (bare number)
//	Sandra Brown - Bittersweet Rain [SIM-76]       -> no series (imprint code)
//	Roger Zelazny - 24 Views of Mt Fuji by Hokusai -> no series (leading number)

// SeriesGuess is a series and volume read out of a book's name.
type SeriesGuess struct {
	// Name is the series as the book's own name gives it.
	Name string
	// Index is the volume, normalised ("03" becomes "3"). Empty when the name
	// names a series but no position.
	Index string
	// Rule names the pattern that matched, so a caller can say why it is
	// proposing this rather than presenting it as fact.
	Rule string
}

var (
	// [Lucky's Marines 01] -- and [Saga of Seven Suns - Saga of Shadows 03],
	// where the innermost segment is the series and the outer one a universe.
	bracketSeriesRe = regexp.MustCompile(`\[([^\[\]]{3,80})\]`)
	// (Dragonriders of Pern - 2), (Codex Alera #2), (The Dreamers, Book 3)
	parenSeriesRe = regexp.MustCompile(`(?i)\(\s*([^()]{3,60}?)\s*(?:[-–—,;]|#|\bbook\b|\bbk\.?|\bvol\.?|\bvolume\b|\bpart\b)\s*(\d{1,3}(?:\.\d+)?)\s*\)`)
	// The History of Middle-earth Vol-7, The Early Asimov- Volume 3
	keywordSeriesRe = regexp.MustCompile(`(?i)^(.{3,60}?)[\s,:;-]+(?:book|bk\.?|vol\.?|volume|part)[\s.:-]*(\d{1,3}(?:\.\d+)?)\b`)
	// Zodiac Academy 6: Fated Throne -- the loosest form, so the tightest rules.
	numberedTitleRe = regexp.MustCompile(`^(.{3,50}?)\s+(\d{1,3})\s*[:\-]\s+\S`)
	// trailing release noise
	nameNoiseRe = regexp.MustCompile(`(?i)\s*\((?:retail|epub|unabridged|v\d+|[a-z]\d+)\)\s*`)
	trailingSep = regexp.MustCompile(`[\s\-–—_,;:.]+$`)
	leadingSep  = regexp.MustCompile(`^[\s\-–—_,;:.]+`)
	digitsOnly  = regexp.MustCompile(`^\d+$`)
	hasLetter   = regexp.MustCompile(`\p{L}`)
)

// maxVolume is the largest volume number these patterns will believe. Long
// series exist -- the library holds a 31-volume one -- but a four-digit number
// in a book's name is a year or part of a title, never a volume.
const maxVolume = 150

// SeriesFromName reads candidate series out of a book's title and filename,
// most trustworthy first. It returns nothing rather than guess.
func SeriesFromName(title, filename, author string) []SeriesGuess {
	out := []SeriesGuess{}
	seen := map[string]struct{}{}
	add := func(name, index, rule string) {
		name = cleanSeriesName(name)
		if !plausibleSeriesName(name) {
			return
		}
		if index != "" && !plausibleVolume(index) {
			// The name may still be a series, but not with this number.
			return
		}
		key := strings.ToLower(name) + "|" + normalizeVolume(index)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, SeriesGuess{Name: name, Index: normalizeVolume(index), Rule: rule})
	}

	for _, raw := range []string{filename, title} {
		s := stripAuthorPrefix(nameNoiseRe.ReplaceAllString(raw, " "), author)
		if s == "" {
			continue
		}

		for _, m := range bracketSeriesRe.FindAllStringSubmatch(s, -1) {
			inner := strings.TrimSpace(m[1])
			// The segment carrying the number is the series; an earlier
			// segment is the wider universe and is offered after it.
			segs := strings.Split(inner, " - ")
			last := strings.TrimSpace(segs[len(segs)-1])
			if name, idx, ok := splitTrailingNumber(last); ok {
				add(name, idx, "bracketed series and volume")
				if len(segs) > 1 {
					add(strings.Join(segs[:len(segs)-1], " - "), "", "bracketed universe")
				}
				continue
			}
			// A bracket with no number still often names the series -- but it
			// is also where imprint codes live. "[Old Man's War]" is a series;
			// "[SIM-76]" is a Silhouette Intimate Moments catalogue number.
			// Require either several words or a word with no digits in it.
			if looksLikeSeriesTitle(inner) {
				add(inner, "", "bracketed series")
			}
		}

		for _, m := range parenSeriesRe.FindAllStringSubmatch(s, -1) {
			add(m[1], m[2], "series and volume in parentheses")
		}
		// A scene-release name, where the parts are separated by dots:
		//
		//   Jonathan.Kellerman.City.Of.The.Dead.Alex.Delaware.37.2022.RETAIL
		//
		// There is no delimiter between the title and the series, so this is
		// only readable because the author and the title are already known:
		// take what sits before the volume number and subtract them. If
		// either is missing from the name, nothing is proposed.
		if name, idx, ok := seriesFromDotRelease(raw, title, author); ok {
			add(name, idx, "dot-separated release name")
		}

		// "<title>: <series>: Book One" and "<title>: <series> | Book Three",
		// where the segment before an explicit "Book N" is the series and the
		// number may be spelled out. 28 books in the library name their series
		// only this way.
		if name, idx, ok := delimitedBookSegment(s); ok {
			add(name, idx, "series before an explicit book number")
		}

		// The two anchored patterns read from the start of the name, so they
		// see the author when the stored author is spelled differently from
		// the filename -- "Kellerman, Jonathan - Alex Delaware 05" yielded
		// the series "Kellerman, Jonathan - Alex Delaware". Try the text
		// after the first separator as well, and offer it first: library
		// filenames lead with the author far more often than a series name
		// contains a dash.
		for _, candidate := range anchorCandidates(s) {
			if m := keywordSeriesRe.FindStringSubmatch(candidate); m != nil {
				add(m[1], m[2], "explicit volume keyword")
			}
			if m := numberedTitleRe.FindStringSubmatch(candidate); m != nil {
				add(m[1], m[2], "numbered title")
			}
		}
	}
	return out
}

// splitTrailingNumber pulls "Lucky's Marines 01" apart.
func splitTrailingNumber(s string) (string, string, bool) {
	m := regexp.MustCompile(`^(.*?)[\s#]+(\d{1,3}(?:\.\d+)?)$`).FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// stripAuthorPrefix removes a leading "Author - " when it is the author we
// already know, so the series patterns see the part of the name that is about
// the book.
func stripAuthorPrefix(s, author string) string {
	s = strings.TrimSpace(s)
	author = strings.TrimSpace(author)
	if author == "" {
		return s
	}
	for _, sep := range []string{" - ", " – ", " — "} {
		prefix := author + sep
		if len(s) > len(prefix) && strings.EqualFold(s[:len(prefix)], prefix) {
			return strings.TrimSpace(s[len(prefix):])
		}
	}
	return s
}

func cleanSeriesName(name string) string {
	name = strings.TrimSpace(name)
	name = leadingSep.ReplaceAllString(name, "")
	name = trailingSep.ReplaceAllString(name, "")
	return strings.Join(strings.Fields(name), " ")
}

func plausibleSeriesName(name string) bool {
	if len([]rune(name)) < 3 || len([]rune(name)) > 80 {
		return false
	}
	if digitsOnly.MatchString(name) || !hasLetter.MatchString(name) {
		return false
	}
	// A "+" is a filename artifact, never part of a series name. One real
	// name in the library reads "Jack Reacher series+Lee Child - Jack Reacher
	// 07 - 18 - The Essential Jack Reacher", and the series it implies is
	// nonsense.
	if strings.Contains(name, "+") {
		return false
	}
	// A name that is mostly digits is a year or a catalogue code.
	digits := 0
	for _, r := range name {
		if r >= '0' && r <= '9' {
			digits++
		}
	}
	return digits*2 < len([]rune(name))
}

// dotReleaseRe finds the volume number in a dot-separated release name: a
// number followed by a four-digit year, which is what distinguishes it from
// any other number in the name.
var dotReleaseRe = regexp.MustCompile(`\.(\d{1,3})\.(?:19|20)\d{2}\.`)

// seriesFromDotRelease reads the series out of a dot-separated release name by
// subtracting what is already known.
func seriesFromDotRelease(raw, title, author string) (string, string, bool) {
	if strings.Count(raw, ".") < 4 {
		return "", "", false
	}
	m := dotReleaseRe.FindStringSubmatchIndex(raw)
	if m == nil {
		return "", "", false
	}
	index := raw[m[2]:m[3]]
	head := strings.Join(strings.Fields(strings.ReplaceAll(raw[:m[0]], ".", " ")), " ")

	// Subtract the author and the title. Both have to be there, or this is
	// not the shape it looks like and guessing would invent a series.
	remainder := head
	for _, known := range []string{author, title} {
		known = strings.Join(strings.Fields(strings.ReplaceAll(known, ".", " ")), " ")
		if known == "" {
			return "", "", false
		}
		cut := cutFold(remainder, known)
		if cut == remainder {
			return "", "", false
		}
		remainder = cut
	}
	return strings.Join(strings.Fields(remainder), " "), index, true
}

// cutFold removes the first case-insensitive occurrence of sub from s.
func cutFold(s, sub string) string {
	i := strings.Index(strings.ToLower(s), strings.ToLower(sub))
	if i < 0 {
		return s
	}
	return s[:i] + " " + s[i+len(sub):]
}

// wordNumerals are the volume numbers that get spelled out. Beyond twelve they
// effectively never are.
var wordNumerals = map[string]string{
	"one": "1", "two": "2", "three": "3", "four": "4", "five": "5", "six": "6",
	"seven": "7", "eight": "8", "nine": "9", "ten": "10", "eleven": "11", "twelve": "12",
}

var bookSegmentRe = regexp.MustCompile(`(?i)^\s*(?:book|bk\.?|vol\.?|volume|part)\s+([a-z]+|\d{1,3})\s*$`)

// delimitedBookSegment reads "Dungeon on Earth: Book One" -- the series is the
// segment before a segment that is nothing but a book number.
//
// Requiring the final segment to be exactly "Book <n>" is what keeps this
// honest: a title that merely contains the word book, or a colon followed by a
// subtitle, does not match.
func delimitedBookSegment(s string) (string, string, bool) {
	segs := regexp.MustCompile(`[:|｜]`).Split(s, -1)
	if len(segs) < 2 {
		return "", "", false
	}
	for i := len(segs) - 1; i >= 1; i-- {
		m := bookSegmentRe.FindStringSubmatch(segs[i])
		if m == nil {
			continue
		}
		num := strings.ToLower(strings.TrimSpace(m[1]))
		if w, ok := wordNumerals[num]; ok {
			num = w
		} else if _, err := strconv.Atoi(num); err != nil {
			continue
		}
		return segs[i-1], num, true
	}
	return "", "", false
}

// anchorCandidates returns the name with a likely leading author dropped, then
// the name whole. A leading segment is treated as an author when it is short
// and carries no digits -- "Kellerman, Jonathan", "J.R.R. Tolkien" -- which is
// what a byline looks like and what a series name does not.
func anchorCandidates(s string) []string {
	out := []string{}
	if head, tail, ok := strings.Cut(s, " - "); ok {
		head = strings.TrimSpace(head)
		tail = strings.TrimSpace(tail)
		words := len(strings.Fields(head))
		if tail != "" && words > 0 && words <= 5 && !strings.ContainsAny(head, "0123456789") {
			out = append(out, tail)
		}
	}
	return append(out, s)
}

// looksLikeSeriesTitle gates the loosest case: a bracket with no volume in it.
// A catalogue code is one token with digits; a series title is prose.
func looksLikeSeriesTitle(s string) bool {
	s = strings.TrimSpace(s)
	if len(strings.Fields(s)) >= 2 {
		return true
	}
	if strings.ContainsAny(s, "0123456789") {
		return false
	}
	letters := 0
	for _, r := range s {
		if hasLetter.MatchString(string(r)) {
			letters++
		}
	}
	return letters >= 4
}

func plausibleVolume(index string) bool {
	f, err := strconv.ParseFloat(index, 64)
	if err != nil {
		return false
	}
	return f > 0 && f <= maxVolume
}

// normalizeVolume turns "03" into "3" and leaves "2.5" alone.
func normalizeVolume(index string) string {
	if index == "" {
		return ""
	}
	f, err := strconv.ParseFloat(index, 64)
	if err != nil {
		return index
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}
