package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/buzzqw/indexarr/internal/store"
)

func TestReleasesQuickFiltersAndWatchlistLink(t *testing.T) {
	env := newTestEnv(t)
	body := get(t, env.handler, "/releases").Body.String()
	for _, want := range []string{
		`data-quick-field="cat" data-quick-value="5000"`,
		`data-quick-field="cat" data-quick-value="2000"`,
		`data-quick-field="quality" data-quick-value="1080p"`,
		`data-quick-field="no_adult"`,
		`href="/watchlist"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("releases page is missing %q", want)
		}
	}
	for _, lang := range []string{"it", "en", "de", "fr", "es", "pl", "zh"} {
		page := get(t, env.handler, "/releases?lang="+lang).Body.String()
		if !strings.Contains(page, `data-quick-field="cat"`) {
			t.Errorf("%s: quick filters are missing", lang)
		}
	}
}

func TestWatchlistShowsSavedSearchesAndRSS(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	now := time.Now()
	release := store.Release{
		DedupKey:    "watch-silo-s03e05",
		Title:       "Silo S03E05 1080p WEB-DL",
		SearchTitle: store.NormalizeSearch("Silo S03E05 1080p WEB-DL"),
		Size:        1 << 30,
		Category:    "5000",
		Magnet:      "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=Silo",
		Protocol:    "torrent",
		PublishedAt: now,
		FirstSeenAt: now,
		LastSeenAt:  now,
	}
	if _, err := env.store.UpsertRelease(ctx, &release); err != nil {
		t.Fatalf("UpsertRelease: %v", err)
	}
	id, err := env.store.AddSavedSearch(ctx, "Silo", "q=Silo&season=3&quality=1080p")
	if err != nil {
		t.Fatalf("AddSavedSearch: %v", err)
	}

	body := get(t, env.handler, "/watchlist").Body.String()
	for _, want := range []string{
		"Watchlist",
		"Silo",
		"Silo S03E05 1080p WEB-DL",
		"/watchlist/" + strconv.FormatInt(id, 10) + "/rss?apikey=" + env.apiKey,
		`data-copy=`,
		`action="/releases/saved/` + strconv.FormatInt(id, 10) + `/delete"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("watchlist page is missing %q", want)
		}
	}

	feedPath := "/watchlist/" + strconv.FormatInt(id, 10) + "/rss"
	unauthorized := get(t, env.handler, feedPath)
	if unauthorized.Code != http.StatusUnauthorized {
		t.Errorf("RSS without apikey = %d, want 401", unauthorized.Code)
	}
	req := httptest.NewRequest(http.MethodGet, feedPath+"?apikey="+env.apiKey, nil)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("RSS feed = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/rss+xml") {
		t.Errorf("Content-Type = %q", ct)
	}
	feed := rec.Body.String()
	for _, want := range []string{
		"<rss version=\"2.0\">",
		"Silo S03E05 1080p WEB-DL",
		"<enclosure url=\"magnet:?xt=urn:btih:",
	} {
		if !strings.Contains(feed, want) {
			t.Errorf("RSS feed is missing %q: %s", want, feed)
		}
	}
}
