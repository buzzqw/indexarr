package web

import (
	"bytes"
	"crypto/subtle"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/buzzqw/indexarr/internal/store"
	"github.com/buzzqw/indexarr/internal/torznabapi"
)

// watchlistEntry is one saved search shown as a card on the Watchlist page.
type watchlistEntry struct {
	ID           int64
	Name         string
	Query        string
	DisplayQuery string
	Chips        []watchlistChip
	Releases     []store.Release
	Total        int64
	RSSURL       string
}

// watchlistChip is one readable active filter of a saved search.
type watchlistChip struct {
	Name  string
	Value string
}

type watchlistPage struct {
	base
	Entries []watchlistEntry
	HasAPI  bool
}

// savedSearchFilter parses the web search query stored in a saved search into
// the store filter used by both the Watchlist preview and its RSS feed.
func savedSearchFilter(query string) (store.Filter, url.Values, error) {
	values, err := url.ParseQuery(query)
	if err != nil {
		return store.Filter{}, nil, err
	}
	searchQuery := strings.TrimSpace(values.Get("q"))
	regexMode := values.Get("regex") == "1"
	include, exclude, parseErr := parseSearchTerms(searchQuery, regexMode)
	if parseErr != nil {
		return store.Filter{}, values, parseErr
	}
	indexerID := int64Param(values.Get("indexer"), 0)
	indexerIDs := int64List(values["indexers"])
	if indexerID > 0 {
		indexerIDs = []int64{indexerID}
	} else if len(indexerIDs) == 1 {
		indexerID = indexerIDs[0]
	}
	minSeeders := int64Param(values.Get("min_seeders"), 0)
	minSizeMB := intParam(values.Get("min_size_mb"), 0)
	maxSizeMB := intParam(values.Get("max_size_mb"), 0)
	if minSizeMB < 0 {
		minSizeMB = 0
	}
	if maxSizeMB < 0 {
		maxSizeMB = 0
	}
	season := intParam(values.Get("season"), 0)
	if season < 0 {
		season = 0
	}
	filter := store.Filter{
		IndexerID:     indexerID,
		IndexerIDs:    indexerIDs,
		Sort:          values.Get("sort"),
		Limit:         5,
		Include:       include,
		Exclude:       exclude,
		Regex:         regexMode,
		FilesOnly:     values.Get("files") == "1",
		ExcludeAdult:  values.Get("no_adult") == "1",
		FavoritesOnly: values.Get("favorites") == "1",
		IncludeHidden: values.Get("hidden") == "1" || values.Get("favorites") == "1",
		MinSeeders:    minSeeders,
		MinSize:       int64(minSizeMB) << 20,
		MaxSize:       int64(maxSizeMB) << 20,
		Season:        season,
		Quality:       choiceValue(values.Get("quality"), "2160p", "1080p+", "1080p", "720p+", "720p", "480p"),
		SourceQuality: choiceValue(values.Get("source_quality"), "webdl", "bluray", "hdtv"),
		Language:      languageFilterValue(values.Get("language")),
	}
	if category := strings.TrimSpace(values.Get("cat")); category != "" {
		filter.Categories = []string{category}
	}
	return filter, values, nil
}

// savedSearchChips renders the active filters of a saved search for the card.
func (s *Server) savedSearchChips(r *http.Request, values url.Values) []watchlistChip {
	add := func(out []watchlistChip, key, labelKey, value string) []watchlistChip {
		value = strings.TrimSpace(value)
		if value == "" {
			return out
		}
		return append(out, watchlistChip{Name: s.translate(r, labelKey), Value: value})
	}
	var out []watchlistChip
	out = add(out, "", "releases.searchLabel", values.Get("q"))
	out = add(out, "", "releases.resolution", values.Get("quality"))
	out = add(out, "", "releases.releaseType", values.Get("source_quality"))
	out = add(out, "", "releases.languageFilter", values.Get("language"))
	out = add(out, "", "releases.minSeeders", values.Get("min_seeders"))
	out = add(out, "", "idx.try.season", values.Get("season"))
	out = add(out, "", "releases.category", values.Get("cat"))
	if values.Get("no_adult") == "1" {
		out = append(out, watchlistChip{Name: s.translate(r, "releases.excludeAdult")})
	}
	if values.Get("favorites") == "1" {
		out = append(out, watchlistChip{Name: s.translate(r, "releases.favorites")})
	}
	return out
}

func displaySavedQuery(values url.Values) string {
	if values == nil {
		return ""
	}
	parts := make([]string, 0, len(values))
	for key, list := range values {
		if len(list) == 0 {
			continue
		}
		parts = append(parts, key+"="+strings.Join(list, ","))
	}
	if len(parts) == 0 {
		return "—"
	}
	// Stable order for the card: the raw form order is not meaningful.
	for i := 1; i < len(parts); i++ {
		for j := i; j > 0 && parts[j] < parts[j-1]; j-- {
			parts[j], parts[j-1] = parts[j-1], parts[j]
		}
	}
	return strings.Join(parts, " · ")
}

func watchlistRSSURL(r *http.Request, base, apiKey string, id int64) string {
	if strings.TrimSpace(apiKey) == "" {
		return ""
	}
	return strings.TrimRight(base, "/") + "/watchlist/" + strconv.FormatInt(id, 10) +
		"/rss?apikey=" + url.QueryEscape(apiKey)
}

func (s *Server) watchlistPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	settings, err := s.store.LoadSettings(ctx)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	saved, err := s.store.ListSavedSearches(ctx)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	base := torznabapi.BaseURL(r, settings)
	data := watchlistPage{
		base:   s.newBaseT(r, "watchlist.title", "watchlist"),
		HasAPI: strings.TrimSpace(settings.APIKey) != "",
	}
	for _, item := range saved {
		entry := watchlistEntry{
			ID:     item.ID,
			Name:   item.Name,
			Query:  item.Query,
			RSSURL: watchlistRSSURL(r, base, settings.APIKey, item.ID),
		}
		filter, values, parseErr := savedSearchFilter(item.Query)
		entry.DisplayQuery = displaySavedQuery(values)
		entry.Chips = s.savedSearchChips(r, values)
		if parseErr == nil {
			if releases, total, searchErr := s.store.SearchReleases(ctx, filter); searchErr == nil {
				entry.Releases = releases
				entry.Total = total
			}
		}
		data.Entries = append(data.Entries, entry)
	}
	s.render(w, r, "watchlist", data, http.StatusOK)
}

// saveSearchAuthorized checks the primary key or an additional key, the same
// contract the Torznab endpoint uses, so the feed URL can be used by an RSS
// reader without a browser session.
func (s *Server) saveSearchAuthorized(r *http.Request, settings store.Settings) (string, bool) {
	provided := strings.TrimSpace(r.URL.Query().Get("apikey"))
	if provided == "" {
		provided = strings.TrimSpace(r.Header.Get("X-Api-Key"))
	}
	if provided == "" || strings.TrimSpace(settings.APIKey) == "" {
		return "", false
	}
	if subtle.ConstantTimeCompare([]byte(provided), []byte(settings.APIKey)) == 1 {
		return provided, true
	}
	if _, found, err := s.store.LookupAPIKey(r.Context(), provided); err == nil && found {
		return provided, true
	}
	return "", false
}

func xmlText(b *bytes.Buffer, value string) {
	_ = xml.EscapeText(b, []byte(value))
}

// watchlistRSS serves an RSS 2.0 feed for one saved search. It uses the same
// filter rules as the Releases page and accepts the Torznab API key in the
// query or in X-Api-Key, so the URL can be pasted into any feed reader.
func (s *Server) watchlistRSS(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := pathID(r)
	if err != nil {
		http.Error(w, "invalid saved search id", http.StatusBadRequest)
		return
	}
	settings, err := s.store.LoadSettings(ctx)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	key, ok := s.saveSearchAuthorized(r, settings)
	if !ok {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		http.Error(w, "invalid API key", http.StatusUnauthorized)
		return
	}
	saved, err := s.store.GetSavedSearch(ctx, id)
	if err != nil {
		http.Error(w, "saved search not found", http.StatusNotFound)
		return
	}
	filter, _, parseErr := savedSearchFilter(saved.Query)
	if parseErr != nil {
		http.Error(w, "invalid saved search", http.StatusBadRequest)
		return
	}
	filter.Limit = 50
	if strings.TrimSpace(filter.Sort) == "" {
		filter.Sort = "recent"
	}
	releases, _, err := s.store.SearchReleases(ctx, filter)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	base := torznabapi.BaseURL(r, settings)
	escapedKey := url.QueryEscape(key)
	var b bytes.Buffer
	b.WriteString(xml.Header)
	b.WriteString(`<rss version="2.0"><channel><title>`)
	xmlText(&b, "indexarr – "+saved.Name)
	b.WriteString(`</title><link>`)
	link := base + "/releases"
	if saved.Query != "" {
		link += "?" + saved.Query
	}
	xmlText(&b, link)
	b.WriteString(`</link><description>`)
	xmlText(&b, s.translate(r, "watchlist.rssDescription", saved.Name))
	b.WriteString(`</description><language>`)
	xmlText(&b, requestLanguage(r).HTML())
	b.WriteString(`</language>`)
	for _, release := range releases {
		itemLink := base + "/releases/" + strconv.FormatInt(release.ID, 10)
		description := release.Title
		if !release.PublishedAt.IsZero() {
			description += " · " + release.PublishedAt.UTC().Format("2006-01-02")
		}
		if release.Size > 0 {
			description += fmt.Sprintf(" · %.2f GB", float64(release.Size)/(1<<30))
		}
		if release.Category != "" {
			description += " · " + categoryLabelForRSS(release.Category)
		}
		b.WriteString(`<item><title>`)
		xmlText(&b, release.Title)
		b.WriteString(`</title><link>`)
		xmlText(&b, itemLink)
		b.WriteString(`</link><guid isPermaLink="false">`)
		guid := release.PublicGUID
		if guid == "" {
			guid = release.DedupKey
		}
		if guid == "" {
			guid = strconv.FormatInt(release.ID, 10)
		}
		xmlText(&b, guid)
		b.WriteString(`</guid>`)
		if !release.PublishedAt.IsZero() {
			b.WriteString(`<pubDate>`)
			xmlText(&b, release.PublishedAt.UTC().Format(time.RFC1123Z))
			b.WriteString(`</pubDate>`)
		}
		b.WriteString(`<description>`)
		xmlText(&b, description)
		b.WriteString(`</description>`)
		enclosure := strings.TrimSpace(release.Magnet)
		enclosureType := "application/x-bittorrent"
		if enclosure == "" && release.Protocol == "usenet" {
			enclosure = base + "/dl/" + strconv.FormatInt(release.ID, 10) + ".nzb?apikey=" + escapedKey
			enclosureType = "application/x-nzb"
		} else if enclosure == "" && release.Ed2k == "" {
			enclosure = base + "/dl/" + strconv.FormatInt(release.ID, 10) + ".torrent?apikey=" + escapedKey
		}
		if enclosure != "" {
			b.WriteString(`<enclosure url="`)
			xmlText(&b, enclosure)
			b.WriteString(`" length="`)
			b.WriteString(strconv.FormatInt(release.Size, 10))
			b.WriteString(`" type="`)
			xmlText(&b, enclosureType)
			b.WriteString(`"/>`)
		}
		b.WriteString(`</item>`)
	}
	b.WriteString(`</channel></rss>`)
	w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b.Bytes())
}

func categoryLabelForRSS(category string) string {
	return "cat " + strings.TrimSpace(category)
}
