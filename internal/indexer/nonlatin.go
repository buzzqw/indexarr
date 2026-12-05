package indexer

import (
	"strings"
	"unicode"

	"github.com/buzzqw/indexarr/internal/store"
)

// The apps search a film or a series under each of its aliases, and the
// aliases come in every script: in the week to 2026-12-05 11% of the searches
// sent to the sites were titles in Chinese, Thai, Hindi, Hebrew or Korean.
// Eight indexers (the Italian sites among them) never found anything for one
// of them in about 360 tries each. A site written in one national language
// only carries titles in its own script, so the query is not sent there.

// Script names used by the non-Latin rule.
const (
	scriptNone       = ""
	scriptLatin      = "latin"
	scriptCyrillic   = "cyrillic"
	scriptGreek      = "greek"
	scriptHan        = "han"
	scriptKana       = "kana"
	scriptHangul     = "hangul"
	scriptThai       = "thai"
	scriptArabic     = "arabic"
	scriptHebrew     = "hebrew"
	scriptDevanagari = "devanagari"
	scriptOther      = "other"
)

var scriptTables = []struct {
	name  string
	table *unicode.RangeTable
}{
	{scriptLatin, unicode.Latin},
	{scriptCyrillic, unicode.Cyrillic},
	{scriptGreek, unicode.Greek},
	{scriptHan, unicode.Han},
	{scriptKana, unicode.Hiragana},
	{scriptKana, unicode.Katakana},
	{scriptHangul, unicode.Hangul},
	{scriptThai, unicode.Thai},
	{scriptArabic, unicode.Arabic},
	{scriptHebrew, unicode.Hebrew},
	{scriptDevanagari, unicode.Devanagari},
}

// queryScript names the script most letters of the query are written in, or
// "" when the query has no letters (an ID search, a bare year).
func queryScript(query string) string {
	counts := map[string]int{}
	letters := 0
	for _, r := range query {
		if !unicode.IsLetter(r) {
			continue
		}
		letters++
		name := scriptOther
		for _, entry := range scriptTables {
			if unicode.Is(entry.table, r) {
				name = entry.name
				break
			}
		}
		counts[name]++
	}
	if letters == 0 {
		return scriptNone
	}
	best, bestCount := scriptNone, 0
	for name, count := range counts {
		if count > bestCount || (count == bestCount && name == scriptLatin) {
			best, bestCount = name, count
		}
	}
	return best
}

// IsNonLatinQuery reports a query mostly written outside the Latin script.
func IsNonLatinQuery(query string) bool {
	script := queryScript(query)
	return script != scriptNone && script != scriptLatin
}

// languageScripts lists the scripts a site in that language carries titles
// in. nil means any script: an English or a multi-language site lists
// releases from everywhere.
func languageScripts(language string) []string {
	language = strings.ToLower(strings.TrimSpace(language))
	if i := strings.IndexAny(language, "-_"); i >= 0 {
		language = language[:i]
	}
	switch language {
	case "", "en", "mul":
		return nil
	case "ru", "uk", "bg", "sr", "be", "kk", "mk":
		return []string{scriptLatin, scriptCyrillic}
	case "zh":
		return []string{scriptLatin, scriptHan}
	case "ja":
		return []string{scriptLatin, scriptHan, scriptKana}
	case "ko":
		return []string{scriptLatin, scriptHangul, scriptHan}
	case "el":
		return []string{scriptLatin, scriptGreek}
	case "ar", "fa":
		return []string{scriptLatin, scriptArabic}
	case "he":
		return []string{scriptLatin, scriptHebrew}
	case "th":
		return []string{scriptLatin, scriptThai}
	case "hi":
		return []string{scriptLatin, scriptDevanagari}
	default:
		return []string{scriptLatin}
	}
}

// What the automatic choice does for a site, as NonLatinAutoBehaviour names it.
const (
	NonLatinAutoSendsAll  = "send"       // English or multi-language site
	NonLatinAutoSkipsAll  = "skip"       // national site in the Latin script
	NonLatinAutoOwnScript = "own-script" // national site in another script
)

// NonLatinAutoBehaviour says what the automatic choice does for a site in
// that language, for the indexer form.
func NonLatinAutoBehaviour(language string) string {
	scripts := languageScripts(language)
	switch {
	case scripts == nil:
		return NonLatinAutoSendsAll
	case len(scripts) == 1:
		return NonLatinAutoSkipsAll
	default:
		return NonLatinAutoOwnScript
	}
}

// skipNonLatinQuery decides whether a query goes to the site. choice is the
// indexer's setting (store.NonLatin*), language the definition's
// meta.language.
func skipNonLatinQuery(choice, language, query string) bool {
	script := queryScript(query)
	if script == scriptNone || script == scriptLatin {
		return false
	}
	switch store.NormalizeNonLatin(choice) {
	case store.NonLatinSend:
		return false
	case store.NonLatinSkip:
		return true
	}
	scripts := languageScripts(language)
	if scripts == nil {
		return false
	}
	for _, accepted := range scripts {
		if accepted == script {
			return false
		}
	}
	return true
}
