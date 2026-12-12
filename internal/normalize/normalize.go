// SPDX-License-Identifier: MIT

// Package normalize contains deterministic, offline metadata cleanups.
//
// Everything here is a pure function of the input string: no network calls, no
// external lookups, no guessing. That is deliberate. These rules run on every
// scan, so they must be idempotent and must never need a human to confirm them.
// Anything that cannot be decided with certainty is reported as needing review
// rather than being rewritten on a hunch.
package normalize

import (
	"regexp"
	"strconv"
	"strings"
)

// Review flags describing why a value could not be safely normalized.
const (
	ReviewAuthorMissing   = "author_missing"
	ReviewAuthorSuspect   = "author_suspect"
	ReviewAuthorAmbiguous = "author_ambiguous"
	ReviewTitleSuspect    = "title_suspect"
)

// nameSuffixes are trailing name parts that look like a "Last, First" inversion
// but are not: "King, Jr." must stay as-is.
var nameSuffixes = map[string]struct{}{
	"jr": {}, "sr": {}, "ii": {}, "iii": {}, "iv": {}, "v": {},
	"phd": {}, "md": {}, "esq": {}, "dds": {},
}

var (
	multiAuthorRe = regexp.MustCompile(`(?i)(\s&\s|\band\b|;|\bwith\b)`)
	writingAsRe   = regexp.MustCompile(`(?i)writing as`)
	hasDigitRe    = regexp.MustCompile(`\d`)
	seriesJunkRe  = regexp.MustCompile(`\s-\s|\(`)
	allCapsWordRe = regexp.MustCompile(`[A-Z]{4,}`)
	initialRe     = regexp.MustCompile(`^[A-Z]\.?$`)
	whitespaceRe  = regexp.MustCompile(`\s+`)
	// A single field that is nothing but 2-4 capitals, optionally
	// period-separated: "J.R.R.", "JRR", "J.N.", "S.A.".
	initialRunRe = regexp.MustCompile(`^(?:[A-Z]\.?){2,4}$`)
	// Punctuation left stuck to a name by a careless export: "Piers Anthony.",
	// "Naomi Novik;", "Norton, Andre;".
	trailingJunkRe     = regexp.MustCompile(`[\s;:,.]+$`)
	spaceBeforeCommaRe = regexp.MustCompile(`\s+,`)
	// Regnal and generational numerals, which look like shouting and like runs
	// of initials but are neither.
	romanNumeralRe = regexp.MustCompile(`^(?:I{1,3}|IV|VI{0,3}|IX|XI{0,3}|XI?V|XVI{0,3}|XI?X)$`)
)

// AuthorResult carries the normalized author plus any review flag raised.
type AuthorResult struct {
	Value   string
	Flag    string
	Changed bool
}

// Author canonicalizes a creator string to "First Last" form and repairs casing.
//
// It refuses to transform anything it cannot prove is a simple inversion:
// multi-author strings, pseudonym phrasing, name suffixes, and author fields
// polluted with series text ("Bujold, Lois McMaster - Vorkosigan 04") are left
// untouched so a later human pass can decide.
func Author(raw string) AuthorResult {
	original := strings.TrimSpace(raw)
	if original == "" {
		return AuthorResult{Value: original, Flag: ReviewAuthorMissing}
	}

	// A creator that is entirely digits or punctuation is corrupt metadata,
	// not a name. Seen in the wild as author="3".
	if !strings.ContainsFunc(original, func(r rune) bool {
		return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
	}) {
		return AuthorResult{Value: original, Flag: ReviewAuthorSuspect}
	}

	out := collapseSpace(original)
	flag := ""

	// Step 0: strip punctuation a careless export left stuck to the name, and
	// tidy a space before the inversion comma. Without this "Norton, Andre;"
	// fails the inversion test on the semicolon and survives as its own author,
	// splitting a 70-book shelf in two.
	out = tidyNamePunctuation(out)

	// Step 1: invert "Last, First" when it is unambiguously that shape.
	if inverted, ok := invertCommaName(out); ok {
		out = inverted
	} else if strings.Contains(out, ",") {
		// Has a comma but did not qualify for inversion -> a human should look.
		flag = ReviewAuthorAmbiguous
	}

	// Step 2: repair shouting. Applied after inversion so "GERARD, CINDY"
	// becomes "Cindy Gerard" rather than stopping at "CINDY GERARD".
	out = fixAllCaps(out)

	// Step 2a: a name typed entirely in lower case. isShouted only catches
	// the opposite mistake, so "steve higgs" survived as its own author.
	out = fixAllLower(out)

	// Step 2b: "Mc" names. titleWord knows this rule but only runs on shouted
	// input, so inverting "Mccaffrey, Anne" produced "Anne Mccaffrey" and gave
	// the library a second McCaffrey shelf.
	out = fixMcCapitalization(out)

	// Step 3: one spelling for runs of initials. "J.R.R. Tolkien",
	// "J. R. R. Tolkien" and "JRR Tolkien" are one author, and leaving them
	// distinct is what gives a library three Tolkien shelves.
	out = canonicalizeInitials(out)

	// Step 4: an all-caps name with no comma may also be reversed
	// ("BROWN SANDRA"), but word order cannot be recovered without a name
	// database, so flag instead of guessing.
	if flag == "" && isShouted(original) && !strings.Contains(original, ",") {
		flag = ReviewAuthorAmbiguous
	}

	return AuthorResult{Value: out, Flag: flag, Changed: out != original}
}

// tidyNamePunctuation removes trailing separators and the space before an
// inversion comma. A trailing period is only removed when it does not belong
// to an initial: "Piers Anthony." loses it, "Philip K. Dick" and a lone
// "J. R. R." keep theirs.
func tidyNamePunctuation(s string) string {
	s = spaceBeforeCommaRe.ReplaceAllString(s, ",")
	trimmed := trailingJunkRe.ReplaceAllString(s, "")
	if trimmed == "" {
		return s
	}
	// A trailing period that belongs to the name stays: an initial ("J. R. R.")
	// or an abbreviated suffix ("King, Jr.").
	if strings.HasSuffix(s, ".") {
		fields := strings.Fields(trimmed)
		if len(fields) > 0 {
			last := fields[len(fields)-1]
			if len([]rune(last)) == 1 {
				return trimmed + "."
			}
			if _, isSuffix := nameSuffixes[strings.ToLower(strings.Trim(last, ".,"))]; isSuffix {
				return trimmed + "."
			}
		}
	}
	return trimmed
}

// canonicalizeInitials rewrites a run of initials to space-separated form with
// a period after each: "J.R.R." and "JRR" both become "J. R. R.".
//
// The library-catalogue convention is chosen over the compact one because it
// is unambiguous: "JN" could be one initial of a two-letter name, whereas
// "J. N." cannot.
func canonicalizeInitials(s string) string {
	fields := strings.Fields(s)
	for i, f := range fields {
		trailingComma := strings.HasSuffix(f, ",")
		core := strings.TrimSuffix(f, ",")
		if !initialRunRe.MatchString(core) {
			// A lone initial written without its period: the "K" in
			// "Philip K Dick", or each letter of "J R R Tolkien". Only
			// interior fields qualify -- a trailing single letter is more
			// likely to be a surname than an initial.
			if len(core) == 1 && core[0] >= 'A' && core[0] <= 'Z' && i < len(fields)-1 {
				fields[i] = core + "."
				if trailingComma {
					fields[i] += ","
				}
			}
			continue
		}
		// Roman-numeral suffixes and honorifics look like initial runs but are
		// not: "III" must not become "I. I. I.".
		if _, isSuffix := nameSuffixes[strings.ToLower(strings.ReplaceAll(core, ".", ""))]; isSuffix {
			continue
		}
		if romanNumeralRe.MatchString(strings.ReplaceAll(core, ".", "")) {
			continue
		}
		letters := []string{}
		for _, r := range core {
			if r >= 'A' && r <= 'Z' {
				letters = append(letters, string(r)+".")
			}
		}
		if len(letters) < 2 {
			continue
		}
		out := strings.Join(letters, " ")
		if trailingComma {
			out += ","
		}
		fields[i] = out
	}
	return strings.Join(fields, " ")
}

// fixAllLower title-cases a name written without any capitals at all.
//
// Lowercase particles are preserved where they are interior, so a
// "ludwig van beethoven" would become "Ludwig van Beethoven" rather than
// "Ludwig Van Beethoven".
func fixAllLower(s string) string {
	if s == "" || s != strings.ToLower(s) {
		return s
	}
	hasLetter := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			hasLetter = true
			break
		}
	}
	if !hasLetter {
		return s
	}
	fields := strings.Fields(s)
	for i, w := range fields {
		if i > 0 && i < len(fields)-1 {
			if _, isParticle := nameParticles[strings.Trim(w, ".,")]; isParticle {
				continue
			}
		}
		fields[i] = titleWord(w)
	}
	return strings.Join(fields, " ")
}

// nameParticles stay lower case inside a name.
var nameParticles = map[string]struct{}{
	"van": {}, "von": {}, "de": {}, "del": {}, "della": {}, "da": {},
	"di": {}, "du": {}, "la": {}, "le": {}, "bin": {}, "ibn": {}, "of": {},
}

// fixMcCapitalization raises the letter after a leading "Mc".
//
// Only "Mc" is handled, not "Mac": McCaffrey and McMaster are near-universal,
// whereas both "MacArthur" and "Macmillan" are correct spellings of real
// names, so touching "Mac" would corrupt as often as it fixed.
func fixMcCapitalization(s string) string {
	fields := strings.Fields(s)
	for i, w := range fields {
		if len(w) < 4 || !strings.HasPrefix(w, "Mc") {
			continue
		}
		third := rune(w[2])
		if third >= 'a' && third <= 'z' {
			fields[i] = w[:2] + strings.ToUpper(w[2:3]) + w[3:]
		}
	}
	return strings.Join(fields, " ")
}

func invertCommaName(s string) (string, bool) {
	if strings.Count(s, ",") != 1 {
		return s, false
	}
	if multiAuthorRe.MatchString(s) || writingAsRe.MatchString(s) {
		return s, false
	}

	parts := strings.SplitN(s, ",", 2)
	last := strings.TrimSpace(parts[0])
	first := strings.TrimSpace(parts[1])
	if last == "" || first == "" {
		return s, false
	}

	// "King, Jr." is a suffix, not an inversion.
	if _, isSuffix := nameSuffixes[strings.ToLower(strings.Trim(first, ". "))]; isSuffix {
		return s, false
	}

	// Series or annotation junk hiding in the creator field.
	if seriesJunkRe.MatchString(first) || hasDigitRe.MatchString(first) {
		return s, false
	}

	return first + " " + last, true
}

// isShouted reports whether a string is written in shouting caps. It tolerates
// small interior lowercase runs so that "LYN McCONCHIE" still counts: the test
// is that the string contains a long all-caps run and has no ordinary
// lowercase word of its own.
func isShouted(s string) bool {
	if len(s) <= 3 || !allCapsWordRe.MatchString(s) {
		return false
	}
	for _, w := range strings.Fields(s) {
		trimmed := strings.Trim(w, ".,'-")
		if trimmed == "" {
			continue
		}
		// A word with no uppercase at all means the string is mixed-case prose,
		// not shouting.
		if trimmed == strings.ToLower(trimmed) {
			return false
		}
	}
	return true
}

func fixAllCaps(s string) string {
	if !isShouted(s) {
		return s
	}
	words := strings.Fields(s)
	for i, w := range words {
		if initialRe.MatchString(w) {
			continue // keep "C." in "Arthur C. Clarke"
		}
		if romanNumeralRe.MatchString(strings.Trim(w, ".,")) {
			continue // a regnal or generational numeral, not shouting
		}
		words[i] = titleWord(w)
	}
	return strings.Join(words, " ")
}

// titleWord capitalizes a single word, preserving interior capitals that are
// part of the name itself ("McConchie", "O'Brien").
func titleWord(w string) string {
	lower := strings.ToLower(w)
	runes := []rune(lower)
	upperNext := true
	for i, r := range runes {
		if upperNext && r >= 'a' && r <= 'z' {
			runes[i] = r - 32
			upperNext = false
			continue
		}
		if r == '\'' || r == '-' || r == '.' {
			upperNext = true
			continue
		}
		// "Mc"/"Mac" prefixes capitalize the following letter.
		if i == 1 && (lower == "mc" || strings.HasPrefix(lower, "mc")) {
			upperNext = true
			continue
		}
		upperNext = false
	}
	out := string(runes)
	if strings.HasPrefix(lower, "mc") && len(out) > 2 {
		out = out[:2] + strings.ToUpper(out[2:3]) + out[3:]
	}
	return out
}

func collapseSpace(s string) string {
	return strings.TrimSpace(whitespaceRe.ReplaceAllString(s, " "))
}

// TitleResult carries a cleaned title plus any series data lifted out of it.
type TitleResult struct {
	Title       string
	Series      string
	SeriesIndex string
	Flag        string
	Changed     bool
}

var (
	// "(Hercule Poirot Series Book 1)", "(Harlequin Crew #2)", "[Vega Jane, Book 4]"
	seriesWithNameRe = regexp.MustCompile(`(?i)\s*[\(\[]\s*([^)\]]*?)[,\s]+(?:#|book\s*|vol\.?\s*|part\s*)\s*(\d+(?:\.\d+)?)\s*[\)\]]\s*$`)
	// "(Book 3)", "(#2)" with no series name attached
	seriesBareNumRe = regexp.MustCompile(`(?i)\s*[\(\[]\s*(?:#|book\s*|vol\.?\s*)\s*(\d+(?:\.\d+)?)\s*[\)\]]\s*$`)
	hashLikeRe      = regexp.MustCompile(`^[0-9a-f]{16,}$`)
	// Release furniture that filenames carry and titles should not: a scan
	// version, a format, or a provenance tag.
	formatMarkerRe = regexp.MustCompile(`(?i)\s*[\(\[]\s*(?:v\s*\d+(?:\.\d+)?|version\s*\d+(?:\.\d+)?|retail|epub|mobi|azw3?|pdf|lit|rtf|unabridged|proofed|scan(?:ned)?|ocr)\s*[\)\]]`)
	// "Xanth 03 - Castle Roogna", "Chronicles of Amber #01 - Nine Princes in
	// Amber", "[Acorna 08] - First Warning". Only a dash separates: after a
	// colon the number is too often part of the real title ("Liberty 1784: The
	// Second War for Independence", "The Primal Hunter 11: A LitRPG Adventure").
	// At most three digits, so a year is never taken for a series position.
	seriesPrefixRe = regexp.MustCompile(`(?i)^\[?\s*([^\[\]]*?)[\s,]*(?:#|book\s*|vol(?:ume)?\.?\s*|part\s*)?(\d{1,3}(?:\.\d+)?)\s*\]?\s+[-–—]\s+(\S.*)$`)
	// Prefix "series names" that only say which volume this is.
	genericSeriesWords = map[string]bool{"book": true, "volume": true, "vol": true, "part": true}
)

// maxSeriesPrefixWords keeps a sentence-like title from being read as a
// series name.
const maxSeriesPrefixWords = 6

// Title strips trailing series annotations from a title and returns them as
// structured series fields. Existing series values take precedence: this only
// fills gaps, it never overwrites data the EPUB already declared.
// editionMarkerRe matches a publishing-stage marker tacked onto a title.
//
// "A Beautiful Friendship-ARC" is an Advance Reader Copy of a novel called
// A Beautiful Friendship. The suffix describes the copy, not the work, and it
// is what made the series lookup miss the book entirely -- no catalogue lists
// a novel by that name. Five books in a 3,840-book library carry one.
//
// The marker is only removed from the END of the title, and only as its own
// word: "Arcadia" and "The Lost Arc" keep their names.
// The bare form requires a hyphen, underscore, dash or bracket in front of it,
// never a plain space: "Raiders of the Lost Arc" is a title whose last word is
// Arc, and an earlier version of this took that word away. The spelled out
// markers are unambiguous enough to allow a space.
//
// "eARC" is the electronic Advance Reader Copy and is just as common -- eleven
// books in a 3,840-book library carry one, in four different shapes:
// "Beginnings-eARC", "Uncompromising Honor - eARC", "Queen of Wands-eARC" and
// "Islands of Rage and Hope (eARC)". The optional e must not make the pattern
// looser anywhere else: "Acorna's Search" and "In Search of the Tomorrow" both
// contain the letters e-a-r-c and must keep their names.
var editionMarkerRe = regexp.MustCompile(`(?i)(?:` +
	`[\-–—_]+\s*e?-?arc\s*$` + `|` +
	`[\s\-–—_]*[(\[]\s*e?-?arc\s*[)\]]\s*$` + `|` +
	`[\s\-–—_]*[(\[]?\s*(?:uncorrected proof|advance read(?:er|ing) copy|galley)\s*[)\]]?\s*$` +
	`)`)

// StripEditionMarker removes a trailing ARC or proof marker from a title. The
// EPUB is not touched: this is how the title is read, not what is written.
func StripEditionMarker(title string) string {
	out := editionMarkerRe.ReplaceAllString(title, "")
	if strings.TrimSpace(out) == "" {
		// The whole title was the marker. Keep what we were given rather than
		// leave a book with no title at all.
		return title
	}
	return strings.TrimSpace(out)
}

func Title(raw, existingSeries, existingIndex string) TitleResult {
	original := strings.TrimSpace(raw)
	if original == "" {
		return TitleResult{Title: original, Flag: ReviewTitleSuspect}
	}

	res := TitleResult{
		Title:       collapseSpace(StripEditionMarker(original)),
		Series:      sanitizeSeriesName(existingSeries),
		SeriesIndex: strings.TrimSpace(existingIndex),
	}

	// A volume number stuck on the end of the series name belongs in the
	// index. The recorded index is only overwritten when it looks like a
	// value nobody chose: a book that really is volume 1 of "The Demon Cycle
	// 01" loses nothing, and one that carries a deliberate index keeps it.
	if name, vol, ok := splitPaddedVolume(res.Series); ok {
		res.Series = sanitizeSeriesName(name)
		if isDefaultSeriesIndex(res.SeriesIndex) {
			res.SeriesIndex = vol
		}
	}

	if m := seriesWithNameRe.FindStringSubmatch(res.Title); m != nil {
		name := collapseSpace(m[1])
		// Guard against eating a real subtitle: require something name-shaped.
		if name != "" && !hasDigitRe.MatchString(name) {
			res.Title = strings.TrimSpace(res.Title[:len(res.Title)-len(m[0])])
			if res.Series == "" {
				res.Series = name
			}
			if res.SeriesIndex == "" {
				res.SeriesIndex = m[2]
			}
		}
	} else if m := seriesBareNumRe.FindStringSubmatch(res.Title); m != nil {
		res.Title = strings.TrimSpace(res.Title[:len(res.Title)-len(m[0])])
		if res.SeriesIndex == "" {
			res.SeriesIndex = m[1]
		}
	}

	if name, idx, rest, ok := splitSeriesPrefix(res.Title); ok {
		res.Title = rest
		if res.Series == "" {
			res.Series = sanitizeSeriesName(name)
		}
		if res.SeriesIndex == "" {
			res.SeriesIndex = idx
		}
	}

	// "(v5.0)", "(epub)", "(retail)" are release furniture, not part of the
	// work's name. Stripped after series parsing so a trailing "(Book 3)" is
	// still available to it.
	if stripped := collapseSpace(formatMarkerRe.ReplaceAllString(res.Title, " ")); stripped != "" {
		res.Title = stripped
	}

	res.Title = fixAllCaps(res.Title)

	// A title that is a bare hash or that we emptied out is not usable.
	if res.Title == "" {
		res.Title = collapseSpace(original)
		res.Flag = ReviewTitleSuspect
	} else if hashLikeRe.MatchString(strings.ToLower(res.Title)) {
		res.Flag = ReviewTitleSuspect
	}

	res.Changed = res.Title != original ||
		res.Series != strings.TrimSpace(existingSeries) ||
		res.SeriesIndex != strings.TrimSpace(existingIndex)
	return res
}

// splitSeriesPrefix splits "Xanth 03 - Castle Roogna" into its series name,
// position and real title. name is empty when the prefix carries only a
// position ("Book 15 - Clarissa Oakes").
func splitSeriesPrefix(title string) (name, index, rest string, ok bool) {
	m := seriesPrefixRe.FindStringSubmatch(title)
	if m == nil {
		return "", "", "", false
	}
	name, index, rest = collapseSpace(m[1]), m[2], strings.TrimSpace(m[3])
	// "Agatha Christie - Hercule Poirot 07 - ..." leads with the author.
	if i := strings.LastIndex(name, " - "); i >= 0 {
		name = strings.TrimSpace(name[i+3:])
	}
	// Brackets or a colon mean the number sits inside a real title, as in
	// "The Complete Vampire Project Series: (Books 1 - 5)".
	if strings.ContainsAny(name, "():") || hasDigitRe.MatchString(name) ||
		len(strings.Fields(name)) > maxSeriesPrefixWords {
		return "", "", "", false
	}
	// "Valdemar 01 - [Mage Wars 03] - The Silver Gryphon" names two series;
	// leave a title that nests them alone rather than guess which one counts.
	if seriesPrefixRe.MatchString(rest) {
		return "", "", "", false
	}
	if genericSeriesWords[strings.ToLower(strings.TrimSuffix(name, "."))] {
		name = ""
	}
	// "03" is position 3; keep "0.5" as written.
	if trimmed := strings.TrimLeft(index, "0"); trimmed != "" && trimmed[0] != '.' {
		index = trimmed
	}
	return name, index, rest, true
}

// sanitizeSeriesName rejects series values that are really genre labels.
// Some EPUBs put "Horror" or "Fantasy" in calibre:series, which would render
// as a nonsense series card grouping unrelated books together.
// paddedVolumeInSeriesName matches a series name with a zero-padded volume
// number stuck on the end: "BLACK 05", "The Demon Cycle 01".
//
// The padding is the whole signal. Real series names do end in numbers --
// Babylon 5, Area 51, Apollo 13 -- but nobody writes Babylon 05, because a
// leading zero exists to make volumes sort. Four Russell Blake books arrived
// with calibre:series "BLACK 01", "BLACK 03", "BLACK 04" and "BLACK 05" and an
// index of 1.0 on every one, so one four-volume series became four one-book
// series, each numbered 1.
var paddedVolumeInSeriesName = regexp.MustCompile(`^(.*\S)[\s\-_#]+(0\d{1,2})$`)

// splitPaddedVolume pulls that number out, returning the series name and the
// volume. It leaves a name with no padded number alone.
func splitPaddedVolume(name string) (string, string, bool) {
	m := paddedVolumeInSeriesName.FindStringSubmatch(strings.TrimSpace(name))
	if m == nil {
		return name, "", false
	}
	n, err := strconv.Atoi(m[2])
	if err != nil || n <= 0 {
		return name, "", false
	}
	return strings.TrimSpace(m[1]), strconv.Itoa(n), true
}

// isDefaultSeriesIndex reports whether an index looks like a value nobody
// chose. A packager that puts the volume in the name tends to leave this at 1.
func isDefaultSeriesIndex(index string) bool {
	switch strings.TrimSpace(index) {
	case "", "0", "1", "1.0", "01":
		return true
	}
	return false
}

func sanitizeSeriesName(raw string) string {
	name := collapseSpace(raw)
	if name == "" {
		return ""
	}
	if CanonicalGenre(name) != "" && len(strings.Fields(name)) <= 2 {
		return ""
	}
	return name
}

// titleByAuthorRe and titleDashAuthorRe match the two shapes in which an
// author's name ends up inside a title: appended after "by", or prefixed
// before a dash. Both are filename conventions that leaked into metadata.
var (
	titleByAuthorRe   = regexp.MustCompile(`(?i)^(.+?)[\s,]+by\s+([^,;]+?)\s*$`)
	titleDashAuthorRe = regexp.MustCompile(`^(.+?)\s+-\s+(.+)$`)
)

// StripAuthorFromTitle removes the author's own name from a title.
//
// "First by Ali Hazelwood" and "Andre Norton - Shadow Hawk" are both the
// filename convention leaking into dc:title, and they show up in the UI as
// exactly the redundancy they are. The author must be known and must actually
// match the phrase being removed, which is what separates this from guessing:
// "Tiger by the Tail" keeps its tail because John Ringo is not in it.
//
// The title is returned unchanged whenever the rule cannot be applied safely.
func StripAuthorFromTitle(title, author string) string {
	t := collapseSpace(title)
	a := collapseSpace(author)
	if t == "" || a == "" {
		return title
	}

	if m := titleByAuthorRe.FindStringSubmatch(t); m != nil {
		if rest := strings.TrimSpace(m[1]); rest != "" && phraseIsAuthor(m[2], a) {
			return rest
		}
	}
	if m := titleDashAuthorRe.FindStringSubmatch(t); m != nil {
		if rest := strings.TrimSpace(m[2]); rest != "" && phraseIsAuthor(m[1], a) {
			return rest
		}
	}
	return title
}

// phraseIsAuthor reports whether phrase names the given author. It demands at
// least two words and near-total overlap, so a single incidental word cannot
// trigger a strip.
func phraseIsAuthor(phrase, author string) bool {
	pt := nameTokens(phrase)
	if len(pt) < 2 {
		return false
	}
	at := nameTokens(author)
	if len(at) == 0 {
		return false
	}
	matched := 0
	for tok := range pt {
		if _, ok := at[tok]; ok {
			matched++
		}
	}
	return float64(matched)/float64(len(pt)) >= 0.75
}

// nameTokens reduces a name to comparable lowercase word stems, dropping
// punctuation so "Philip K. Dick" and "philip k dick" agree.
func nameTokens(s string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9')
	}) {
		if w != "" {
			out[w] = struct{}{}
		}
	}
	return out
}
