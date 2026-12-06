package web

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/buzzqw/indexarr/internal/indexer"
	"github.com/buzzqw/indexarr/internal/store"
)

const releasesPerPage = 50

type dashboardPage struct {
	base
	Status       HomeStatus
	Activity     store.HomeActivity
	Stored       store.StoredStats
	NextStep     *homeNextStep
	Clients      []store.DownloadClient
	SuggestedURL string
}

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	settings, err := s.store.LoadSettings(ctx)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	indexers, err := s.store.ListIndexers(ctx)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	// First run: the dashboard is replaced by the four-step wizard until the
	// operator adds an indexer, finishes or explicitly skips it.
	if s.shouldShowSetup(r, settings, len(indexers)) {
		data, err := s.setupData(r, 1)
		if err != nil {
			s.renderError(w, r, http.StatusInternalServerError, err.Error())
			return
		}
		s.render(w, r, "setup", data, http.StatusOK)
		return
	}
	status := s.HomeStatus(ctx)
	activity, err := s.store.CachedHomeActivity(ctx)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	clients, err := s.store.ListDownloadClients(ctx)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	stored, err := s.store.StoredStats(ctx, time.Now())
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	s.render(w, r, "dashboard", dashboardPage{
		base:         s.newBaseT(r, "dashboard.title", "dashboard"),
		Status:       status,
		Activity:     activity,
		Stored:       stored,
		NextStep:     s.nextStep(ctx, status, settings, len(clients), activity.AppSearches),
		Clients:      clients,
		SuggestedURL: suggestedPublicURL(r),
	}, http.StatusOK)
}

type releasesPage struct {
	base
	Releases       []store.Release
	Provenance     map[int64]store.ReleaseProvenance
	ReturnURL      string
	ExportURLCSV   string
	ExportURLJSON  string
	Filter         store.Filter
	LiveSince      int64
	LiveLimit      int
	Indexers       []store.Indexer
	Pager          pager
	Query          string
	Indexer        int64
	Category       string
	Sort           string
	Regex          bool
	FilesOnly      bool
	ExcludeAdult   bool
	InvalidRegex   string
	FavoritesOnly  bool
	ShowHidden     bool
	ShowDuplicates bool
	MinSeeders     int64
	MinSizeMB      int
	MaxSizeMB      int
	// MinSeedersText, MinSizeText and MaxSizeText are the raw query values. An
	// unset numeric filter is rendered as an empty field, never as 0.
	MinSeedersText string
	MinSizeText    string
	MaxSizeText    string
	// Season keeps the releases of one season; an unset filter is rendered as
	// an empty field, never as 0.
	Season              int
	SeasonText          string
	Quality             string
	SourceQuality       string
	Language            string
	AdvancedFilterCount int
	// MoreFilterCount counts what is set inside the closed "Filters and
	// options" panel (advanced filters, category, a choice of indexers), so
	// its summary says whether something hides results.
	MoreFilterCount int
	// SearchMoreOpen opens that panel when something in it is set.
	SearchMoreOpen bool
	// View is "titles" (one group per title, the best copy first) or
	// "releases" (the flat, paged list). Grouped is true for the title view.
	View        string
	ViewChosen  string
	Grouped     bool
	Groups      []releaseGroup
	GroupCounts map[string]int
	// GroupedFrom is how many releases the title view grouped, out of
	// GroupedTotal matching ones.
	GroupedFrom    int
	GroupedTotal   int64
	GroupedPartial bool
	// ViewTitlesURL and ViewReleasesURL keep the current search and switch
	// the view.
	ViewTitlesURL   string
	ViewReleasesURL string
	// HasClient makes Send the main action of a row.
	HasClient     bool
	SavedSearches []store.SavedSearch
	CurrentQuery  string
	// SearchSource is "catalog" or "live": the single search form above the
	// results uses one radio to choose where the query goes.
	SearchSource string
	IndexerIDs   []int64
	// Live search form and its last outcome. The normal cache search leaves
	// LivePerformed false and renders only the filter form.
	LiveForm      liveSearchForm
	LiveIndexers  []liveIndexerOption
	LivePerformed bool
	LiveOutcomes  []indexer.LiveIndexerResult
	LiveStored    int
	LiveError     string
}

// liveSearchForm is the state of the on-demand fan-out form. Its fields mirror
// indexer.LiveQuery so a POST can rebuild the request without sharing names
// with the cache filter form above it.
type liveSearchForm struct {
	Mode       string
	Query      string
	Season     int
	Episode    int
	Year       int
	IMDbID     string
	TMDbID     string
	TVDbID     string
	Artist     string
	Album      string
	Author     string
	Title      string
	Category   string
	IndexerIDs []int64
	Limit      int
}

// liveIndexerOption is one row of the multi-select. Selected is resolved in the
// handler so the template never needs an ID lookup helper.
type liveIndexerOption struct {
	ID       int64
	Name     string
	Selected bool
}

func (s *Server) releasesPage(w http.ResponseWriter, r *http.Request) {
	s.renderReleases(w, r, false)
}

func (s *Server) releasesResults(w http.ResponseWriter, r *http.Request) {
	s.renderReleases(w, r, true)
}

// releasesSearch is the single POST target of the Search page. One radio picks
// the source: "live" runs the fan-out now, anything else becomes the normal
// catalogue URL so pagination and saved searches keep working.
func (s *Server) releasesSearch(w http.ResponseWriter, r *http.Request) {
	if choiceValue(r.FormValue("source"), "catalog", "live") == "live" {
		s.renderLiveSearch(w, r, parseLiveSearchForm(r))
		return
	}
	values := url.Values{}
	for _, key := range []string{
		"q", "regex", "files", "cat", "sort", "quality", "source_quality",
		"season", "language", "min_seeders", "min_size_mb", "max_size_mb",
		"favorites", "no_adult", "hidden", "duplicates",
	} {
		if value := strings.TrimSpace(r.FormValue(key)); value != "" {
			values.Set(key, value)
		}
	}
	for _, id := range int64List(r.Form["indexers"]) {
		values.Add("indexers", strconv.FormatInt(id, 10))
	}
	target := "/releases"
	if encoded := values.Encode(); encoded != "" {
		target += "?" + encoded
	}
	redirect(w, r, target, "", "")
}

func (s *Server) renderReleases(w http.ResponseWriter, r *http.Request, partial bool) {
	data, err := s.releasesData(r)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if partial {
		s.renderPartial(w, r, "releases_results", data)
		return
	}
	s.render(w, r, "releases", data, http.StatusOK)
}

func (s *Server) releasesData(r *http.Request) (releasesPage, error) {
	query := r.URL.Query()
	searchSource := choiceValue(query.Get("source"), "catalog", "live")
	if searchSource == "" {
		searchSource = "catalog"
	}
	searchQuery := strings.TrimSpace(query.Get("q"))
	regexMode := query.Get("regex") == "1"
	filesOnly := query.Get("files") == "1"
	excludeAdult := query.Get("no_adult") == "1"
	page := intParam(query.Get("page"), 1)
	if page < 1 {
		page = 1
	}
	indexerID := int64Param(query.Get("indexer"), 0)
	if indexerID == 0 {
		// Keep old ?source= links working.
		indexerID = int64Param(query.Get("source"), 0)
	}
	// The unified form uses one multi-select for both sources. The old
	// ?indexer= link still wins when it is present on its own.
	indexerIDs := int64List(query["indexers"])
	if indexerID > 0 {
		indexerIDs = []int64{indexerID}
	} else if len(indexerIDs) == 1 {
		indexerID = indexerIDs[0]
	}
	category := strings.TrimSpace(query.Get("cat"))
	sortMode := query.Get("sort")
	favoritesOnly := query.Get("favorites") == "1"
	showHidden := query.Get("hidden") == "1"
	showDuplicates := query.Get("duplicates") == "1"
	minSeedersRaw := strings.TrimSpace(query.Get("min_seeders"))
	minSizeRaw := strings.TrimSpace(query.Get("min_size_mb"))
	maxSizeRaw := strings.TrimSpace(query.Get("max_size_mb"))
	minSeeders := int64Param(minSeedersRaw, 0)
	minSizeMB := intParam(minSizeRaw, 0)
	maxSizeMB := intParam(maxSizeRaw, 0)
	if minSizeMB < 0 {
		minSizeMB = 0
	}
	if maxSizeMB < 0 {
		maxSizeMB = 0
	}
	quality := choiceValue(query.Get("quality"), "2160p", "1080p+", "1080p", "720p+", "720p", "480p")
	season := intParam(query.Get("season"), 0)
	if season < 0 {
		season = 0
	}
	sourceQuality := choiceValue(query.Get("source_quality"), "webdl", "bluray", "hdtv")
	language := languageFilterValue(query.Get("language"))
	include, exclude, parseErr := parseSearchTerms(searchQuery, regexMode)

	minSeedersText := ""
	if minSeeders > 0 {
		minSeedersText = minSeedersRaw
	}
	minSizeText := ""
	if minSizeMB > 0 {
		minSizeText = minSizeRaw
	}
	maxSizeText := ""
	if maxSizeMB > 0 {
		maxSizeText = maxSizeRaw
	}
	seasonText := ""
	if season > 0 {
		seasonText = strings.TrimSpace(query.Get("season"))
	}
	advancedFilterCount := 0
	if quality != "" {
		advancedFilterCount++
	}
	if season > 0 {
		advancedFilterCount++
	}
	if sourceQuality != "" {
		advancedFilterCount++
	}
	if language != "" {
		advancedFilterCount++
	}
	if minSeeders > 0 {
		advancedFilterCount++
	}
	if minSizeMB > 0 {
		advancedFilterCount++
	}
	if maxSizeMB > 0 {
		advancedFilterCount++
	}
	if favoritesOnly {
		advancedFilterCount++
	}
	if showHidden {
		advancedFilterCount++
	}
	if showDuplicates {
		advancedFilterCount++
	}
	if filesOnly {
		advancedFilterCount++
	}
	if excludeAdult {
		advancedFilterCount++
	}

	indexers, _ := s.store.ListIndexers(r.Context())
	saved, _ := s.store.ListSavedSearches(r.Context())
	current := query
	current.Del("page")
	current.Del("csrf")
	data := releasesPage{
		base:                s.newBaseT(r, "releases.title", "releases"),
		Indexers:            indexers,
		Query:               searchQuery,
		Indexer:             indexerID,
		Category:            category,
		Sort:                sortMode,
		Regex:               regexMode,
		FilesOnly:           filesOnly,
		ExcludeAdult:        excludeAdult,
		FavoritesOnly:       favoritesOnly,
		ShowHidden:          showHidden,
		ShowDuplicates:      showDuplicates,
		MinSeeders:          minSeeders,
		MinSizeMB:           minSizeMB,
		MaxSizeMB:           maxSizeMB,
		MinSeedersText:      minSeedersText,
		MinSizeText:         minSizeText,
		MaxSizeText:         maxSizeText,
		Season:              season,
		SeasonText:          seasonText,
		Quality:             quality,
		SourceQuality:       sourceQuality,
		Language:            language,
		AdvancedFilterCount: advancedFilterCount,
		SavedSearches:       saved,
		CurrentQuery:        current.Encode(),
		SearchSource:        searchSource,
		IndexerIDs:          indexerIDs,
	}
	data.LiveForm = liveSearchForm{Mode: "search"}
	data.LiveIndexers = liveIndexerOptions(indexers, indexerIDs, true)
	data.MoreFilterCount = advancedFilterCount
	if category != "" {
		data.MoreFilterCount++
	}
	if chosen := len(indexerIDs); chosen > 0 && chosen < len(data.LiveIndexers) {
		data.MoreFilterCount++
	}
	data.SearchMoreOpen = data.MoreFilterCount > 0
	// The title view is the default once there is something to look for: a
	// list of thousands of rows reads better as titles with their best copy.
	data.View = choiceValue(query.Get("view"), "titles", "releases")
	data.ViewChosen = data.View
	if data.View == "" {
		data.View = "releases"
		if searchQuery != "" {
			data.View = "titles"
		}
	}
	data.Grouped = data.View == "titles"
	for view, target := range map[string]*string{"titles": &data.ViewTitlesURL, "releases": &data.ViewReleasesURL} {
		values := url.Values{}
		for key, list := range current {
			values[key] = append([]string(nil), list...)
		}
		values.Set("view", view)
		*target = "/releases?" + values.Encode()
	}
	if clients, err := s.store.ListDownloadClients(r.Context()); err == nil {
		for _, client := range clients {
			if client.Enabled {
				data.HasClient = true
				break
			}
		}
	}
	if parseErr != nil {
		data.InvalidRegex = parseErr.Error()
		data.Pager = newPager(r, "/releases", 0, releasesPerPage, 0)
		return data, nil
	}

	filter := store.Filter{
		IndexerID:     indexerID,
		IndexerIDs:    indexerIDs,
		Sort:          sortMode,
		Limit:         releasesPerPage,
		Offset:        (page - 1) * releasesPerPage,
		Include:       include,
		Exclude:       exclude,
		Regex:         regexMode,
		FilesOnly:     filesOnly,
		ExcludeAdult:  excludeAdult,
		FavoritesOnly: favoritesOnly,
		IncludeHidden: showHidden || favoritesOnly,
		MinSeeders:    minSeeders,
		MinSize:       int64(minSizeMB) << 20,
		MaxSize:       int64(maxSizeMB) << 20,
		Season:        season,
		Quality:       quality,
		SourceQuality: sourceQuality,
		Language:      language,
	}
	if category != "" {
		filter.Categories = []string{category}
	}
	if data.Grouped {
		filter.Limit = groupedLimit
		filter.Offset = 0
	}
	releases, total, err := s.store.SearchReleases(r.Context(), filter)
	if err != nil {
		return data, err
	}
	if !showDuplicates {
		before := len(releases)
		releases = store.FuseReleases(releases)
		if merged := int64(before - len(releases)); merged > 0 && total > merged {
			total -= merged
		}
	}
	data.Releases = releases
	data.Filter = filter
	data.Pager = newPager(r, "/releases", total, releasesPerPage, filter.Offset)
	if data.Grouped {
		data.Groups = groupReleases(releases)
		data.GroupCounts = groupKindCounts(data.Groups)
		data.GroupedFrom = len(releases)
		data.GroupedTotal = total
		data.GroupedPartial = total > int64(len(releases))
	}
	data.ReturnURL = "/releases"
	if data.CurrentQuery != "" {
		data.ReturnURL += "?" + data.CurrentQuery
	}
	data.ExportURLCSV = "/releases/export?format=csv"
	data.ExportURLJSON = "/releases/export?format=json"
	if data.CurrentQuery != "" {
		data.ExportURLCSV += "&" + data.CurrentQuery
		data.ExportURLJSON += "&" + data.CurrentQuery
	}
	if ids := releaseIDs(releases); len(ids) > 0 {
		provenance, err := s.store.ReleaseProvenance(r.Context(), ids)
		if err != nil {
			return data, err
		}
		data.Provenance = provenance
	}
	return data, nil
}

func releaseIDs(releases []store.Release) []int64 {
	ids := make([]int64, 0, len(releases))
	for _, release := range releases {
		ids = append(ids, release.ID)
	}
	return ids
}

type releasePage struct {
	base
	Release        store.Release
	Sources        []store.ReleaseSourceInfo
	TorrentURL     string
	DownloadClient string
}

func (s *Server) releasePage(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.renderError(w, r, http.StatusBadRequest, s.translate(r, "releases.error.invalidID"))
		return
	}
	release, err := s.store.GetRelease(r.Context(), id)
	if err != nil {
		s.renderError(w, r, http.StatusNotFound, s.translate(r, "releases.error.notFound"))
		return
	}
	clientName := ""
	indexerID := int64(0)
	if found, ok, lookupErr := s.store.IndexerForRelease(r.Context(), release.ID); lookupErr == nil && ok {
		indexerID = found.ID
	}
	if cfg, name, err := s.resolveDownloadClientFor(r.Context(), release.Protocol, indexerID); err == nil {
		_ = cfg
		clientName = name
	}
	sources, _ := s.store.ReleaseSourcesFor(r.Context(), release.ID)
	s.render(w, r, "release", releasePage{
		base:           s.newBaseT(r, "releases.title", "releases"),
		Release:        release,
		Sources:        sources,
		TorrentURL:     fmt.Sprintf("/releases/%d/torrent", release.ID),
		DownloadClient: clientName,
	}, http.StatusOK)
}

func (s *Server) releaseTorrent(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.renderError(w, r, http.StatusBadRequest, s.translate(r, "releases.error.invalidID"))
		return
	}
	release, err := s.store.GetRelease(r.Context(), id)
	if err != nil {
		s.renderError(w, r, http.StatusNotFound, s.translate(r, "releases.error.notFound"))
		return
	}
	if len(release.Torrent) == 0 {
		s.renderError(w, r, http.StatusNotFound, s.translate(r, "releases.error.noTorrent"))
		return
	}
	w.Header().Set("Content-Type", "application/x-bittorrent")
	w.Header().Set("Content-Disposition", `attachment; filename="`+downloadFilename(release.Title)+`"`)
	w.Header().Set("Content-Length", strconv.Itoa(len(release.Torrent)))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(release.Torrent)
}

func (s *Server) releaseDelete(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		redirect(w, r, "/releases", "", s.translate(r, "releases.error.invalidID"))
		return
	}
	deleted, err := s.store.DeleteRelease(r.Context(), id)
	if err != nil {
		redirect(w, r, "/releases", "", err.Error())
		return
	}
	if !deleted {
		redirect(w, r, "/releases", "", s.translate(r, "releases.error.notFound"))
		return
	}
	redirect(w, r, "/releases", s.translate(r, "releases.deleted"), "")
}

func (s *Server) releasesDelete(w http.ResponseWriter, r *http.Request) {
	ids := releaseIDsFromForm(r)
	if len(ids) == 0 {
		redirect(w, r, bulkReturnURL(r), "", s.translate(r, "releases.noneSelected"))
		return
	}
	removed, err := s.store.DeleteReleases(r.Context(), ids)
	if err != nil {
		redirect(w, r, bulkReturnURL(r), "", err.Error())
		return
	}
	redirect(w, r, bulkReturnURL(r), s.translate(r, "releases.deletedCount", removed), "")
}

// releaseIDsFromForm reads the ids checkboxes of the results table. Invalid
// values are ignored so one bad row cannot block the other selected rows.
func releaseIDsFromForm(r *http.Request) []int64 {
	var ids []int64
	for _, raw := range r.Form["ids"] {
		value, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err == nil && value > 0 {
			ids = append(ids, value)
		}
	}
	return ids
}

func pathID(r *http.Request) (int64, error) {
	value, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("id")), 10, 64)
	if err != nil || value <= 0 {
		return 0, fmt.Errorf("invalid id")
	}
	return value, nil
}

func intParam(raw string, fallback int) int {
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return fallback
	}
	return value
}

func int64Param(raw string, fallback int64) int64 {
	value, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || value < 0 {
		return fallback
	}
	return value
}

// int64List turns the repeated indexers= values of the unified search form into
// a deduplicated selection. Invalid and non-positive values are ignored.
func int64List(values []string) []int64 {
	out := make([]int64, 0, len(values))
	seen := make(map[int64]bool, len(values))
	for _, raw := range values {
		value, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil || value <= 0 || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}
