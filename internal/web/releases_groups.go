package web

import (
	"context"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/buzzqw/indexarr/internal/dedup"
	"github.com/buzzqw/indexarr/internal/indexer"
	"github.com/buzzqw/indexarr/internal/store"
)

// groupedLimit is how many releases the title view reads and groups. A query
// answered by thousands of rows is grouped on its first page of this size, in
// the order chosen by the sort; the release view still pages through all.
const groupedLimit = 500

// Kinds of a title group. "other" covers music, books, software and every
// release that names neither an episode nor a film category.
const (
	groupKindSeries = "series"
	groupKindMovie  = "movie"
	groupKindOther  = "other"
)

// releaseGroup is one title of the title view: the releases that share a
// name (and, for a film, its year), the best copy first.
type releaseGroup struct {
	Key   string
	Name  string
	Kind  string
	Year  int
	Count int
	// Rows holds the releases of the title; Rows[0] is the best copy.
	Rows []store.Release
	// Seasons lists the seasons the releases of a series cover.
	Seasons []int
	// SeasonsText is Seasons written for the page ("1, 2, 5").
	SeasonsText string
}

// releaseRow is what the shared row template needs: the release, its
// provenance, whether it is one of the hidden "other copies" of a title and
// whether a download client exists (Send becomes the main action).
type releaseRow struct {
	Release   store.Release
	Prov      store.ReleaseProvenance
	HasProv   bool
	More      bool
	Group     int
	HasClient bool
}

func newReleaseRow(release store.Release, provenance map[int64]store.ReleaseProvenance, more bool, group int, hasClient bool) releaseRow {
	prov, ok := provenance[release.ID]
	return releaseRow{Release: release, Prov: prov, HasProv: ok, More: more, Group: group, HasClient: hasClient}
}

// groupKind tells a series from a film. The category of the source wins
// (Torznab 5000 TV, 2000 movies); without one, an episode or a season marker
// makes a series and a year without them makes a film.
func groupKind(release store.Release, features dedup.Features) string {
	category := strings.TrimSpace(release.Category)
	// "Season: 6" or "Stagione 2" written in full is a series too.
	if lower := strings.ToLower(release.Title); seasonWord.MatchString(lower) {
		features.Season = 1
	}
	switch {
	case strings.HasPrefix(category, "5"):
		return groupKindSeries
	case strings.HasPrefix(category, "2"):
		if features.Season > 0 || features.Episode > 0 {
			return groupKindSeries
		}
		return groupKindMovie
	case category != "" && category != "0" && category != "8000":
		return groupKindOther
	}
	if features.Season > 0 || features.Episode > 0 {
		return groupKindSeries
	}
	if features.Year > 0 {
		return groupKindMovie
	}
	return groupKindOther
}

var seasonWord = regexp.MustCompile(`\b(season|stagione|saison|staffel|temporada)\b`)

var resolutionRank = map[string]int{"2160p": 4, "1080p": 3, "720p": 2, "480p": 1}

// betterCopy orders the copies of one title: a copy someone shares first,
// then the higher resolution, then more seeders, then the newer one.
func betterCopy(a, b store.Release) bool {
	aLive, bLive := a.Seeders > 0, b.Seeders > 0
	if aLive != bLive {
		return aLive
	}
	ar, br := resolutionRank[dedup.Extract(a.Title).Resolution], resolutionRank[dedup.Extract(b.Title).Resolution]
	if ar != br {
		return ar > br
	}
	if a.Seeders != b.Seeders {
		return a.Seeders > b.Seeders
	}
	return a.PublishedAt.After(b.PublishedAt)
}

// groupReleases groups releases by title. The name comes from the release
// name without its technical tail; a film keeps its year in the key, so two
// films of a saga with the same words stay apart. Groups keep the order of
// their first release, which is the order chosen by the sort.
func groupReleases(releases []store.Release) []releaseGroup {
	index := map[string]int{}
	var groups []releaseGroup
	for _, release := range releases {
		features := dedup.Extract(release.Title)
		name := groupName(dedup.SearchName(release.Title))
		if name == "" {
			name = strings.TrimSpace(release.Title)
		}
		kind := groupKind(release, features)
		key := kind + "|" + groupKey(name)
		if kind == groupKindMovie && features.Year > 0 {
			key += "|" + strconv.Itoa(features.Year)
		}
		at, ok := index[key]
		if !ok {
			at = len(groups)
			index[key] = at
			group := releaseGroup{Key: key, Name: titleWords(name), Kind: kind}
			if kind == groupKindMovie {
				group.Year = features.Year
			}
			groups = append(groups, group)
		}
		group := &groups[at]
		group.Rows = append(group.Rows, release)
		group.Count++
		if kind == groupKindSeries && features.Season > 0 && !containsInt(group.Seasons, features.Season) {
			group.Seasons = append(group.Seasons, features.Season)
		}
	}
	for i := range groups {
		rows := groups[i].Rows
		sort.SliceStable(rows, func(a, b int) bool { return betterCopy(rows[a], rows[b]) })
		sort.Ints(groups[i].Seasons)
		parts := make([]string, 0, len(groups[i].Seasons))
		for _, season := range groups[i].Seasons {
			parts = append(parts, strconv.Itoa(season))
		}
		groups[i].SeasonsText = strings.Join(parts, ", ")
	}
	return groups
}

// groupNoise are words of a release name that say how it was made, not which
// title it is: left in the name they split one film into several titles.
var groupNoise = map[string]bool{
	"hybrid": true, "3d": true, "sbs": true, "hsbs": true, "fsbs": true, "full-sbs": true,
	"half-sbs": true, "ou": true, "hou": true, "imax": true, "remastered": true,
	"extended": true, "uncut": true, "unrated": true, "theatrical": true, "multi": true,
	// Language tags the name cleaner leaves behind.
	"dual": true, "fre": true, "ger": true, "jpn": true, "esp": true, "spa": true, "fra": true,
	"deu": true, "rus": true, "kor": true, "chi": true, "jap": true, "ita": true, "eng": true,
}

// groupName cleans the searchable name of a release for the title view: it
// drops IMDb ids (tt0080684) and the words in groupNoise.
func groupName(name string) string {
	words := strings.Fields(strings.ToLower(name))
	kept := words[:0]
	for _, word := range words {
		if groupNoise[word] || resolutionWord.MatchString(word) || !strings.ContainsFunc(word, isLetterOrDigit) ||
			(len(word) > 6 && strings.HasPrefix(word, "tt") && strings.Trim(word[2:], "0123456789") == "") {
			continue
		}
		kept = append(kept, word)
	}
	return strings.Join(kept, " ")
}

var resolutionWord = regexp.MustCompile(`^\d{3,4}[pi]$`)

func isLetterOrDigit(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// groupKey is the name as the title view compares it: letters and digits
// only, so "Saga: The Return" and "Saga The Return" are one title.
func groupKey(name string) string {
	var b strings.Builder
	space := false
	for _, r := range strings.ToLower(name) {
		if isLetterOrDigit(r) {
			b.WriteRune(r)
			space = false
		} else if !space && b.Len() > 0 {
			b.WriteByte(' ')
			space = true
		}
	}
	return strings.TrimSpace(b.String())
}

func containsInt(values []int, value int) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}

// titleWords writes a lower-cased name with capitals at the start of each
// word, keeping Roman numerals in capitals ("Episode II").
func titleWords(name string) string {
	words := strings.Fields(name)
	for i, word := range words {
		lower := strings.ToLower(word)
		switch lower {
		case "ii", "iii", "iv", "vi", "vii", "viii", "ix", "xi", "xii":
			words[i] = strings.ToUpper(word)
			continue
		}
		runes := []rune(lower)
		if len(runes) > 0 {
			words[i] = strings.ToUpper(string(runes[0])) + string(runes[1:])
		}
	}
	return strings.Join(words, " ")
}

// groupKindCounts counts the titles of each kind, for the kind buttons.
func groupKindCounts(groups []releaseGroup) map[string]int {
	counts := map[string]int{"all": len(groups)}
	for _, group := range groups {
		counts[group.Kind]++
	}
	return counts
}

// releasesLiveRefresh is the background live search of the catalogue view: the
// page shows the stored releases at once and asks the indexers meanwhile; when
// they answer, it reloads the results, which now include what they stored.
// The answer is JSON, so the page stays where it is.
func (s *Server) releasesLiveRefresh(w http.ResponseWriter, r *http.Request) {
	form := parseLiveSearchForm(r)
	if !form.hasTerms() {
		pairJSON(w, http.StatusOK, map[string]any{"ok": false, "msg": s.translate(r, "releases.liveValidation")})
		return
	}
	if s.native == nil {
		pairJSON(w, http.StatusOK, map[string]any{"ok": false, "msg": s.translate(r, "releases.liveUnavailable")})
		return
	}
	if len(form.IndexerIDs) == 0 {
		indexers, _ := s.store.ListIndexers(r.Context())
		for _, option := range liveIndexerOptions(indexers, nil, true) {
			form.IndexerIDs = append(form.IndexerIDs, option.ID)
		}
	}
	if len(form.IndexerIDs) == 0 {
		pairJSON(w, http.StatusOK, map[string]any{"ok": false, "msg": s.translate(r, "releases.liveNoIndexers")})
		return
	}
	timeout := 20 * time.Second
	if settings, err := s.store.LoadSettings(r.Context()); err == nil && settings.TorznabLiveTimeout > 0 {
		timeout = time.Duration(settings.TorznabLiveTimeout) * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	result, err := s.native.SearchLive(ctx, indexer.LiveQuery{
		Mode:       form.Mode,
		Query:      form.Query,
		Categories: form.categoryIDs(),
		Limit:      liveLimit(form.Limit),
		IndexerIDs: form.IndexerIDs,
		ForceLive:  true,
	})
	answered, failed := 0, 0
	for _, outcome := range result.Indexers {
		switch {
		case outcome.Err != "" || outcome.TimedOut:
			failed++
		case !outcome.Skipped:
			answered++
		}
	}
	out := map[string]any{"ok": err == nil, "stored": result.Stored, "asked": len(result.Indexers), "answered": answered, "failed": failed}
	if err != nil {
		out["msg"] = s.translate(r, "releases.liveFailed", err.Error())
	}
	pairJSON(w, http.StatusOK, out)
}
