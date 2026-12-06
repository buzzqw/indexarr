package web

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/buzzqw/indexarr/internal/dedup"
	"github.com/buzzqw/indexarr/internal/store"
)

var dedupExtract = dedup.Extract

func TestGroupReleasesByTitleKindAndBestCopy(t *testing.T) {
	releases := []store.Release{
		{ID: 1, Title: "Space Saga 1977 720p ITA WEB", Category: "2040", Seeders: 50},
		{ID: 2, Title: "Space Saga 1977 1080p ITA BluRay", Category: "2040", Seeders: 10},
		{ID: 3, Title: "Space Saga 1977 2160p ITA", Category: "2040", Seeders: 0},
		{ID: 4, Title: "Space Saga 1980 1080p ITA", Category: "2040", Seeders: 5},
		{ID: 5, Title: "Space Saga Rebels S01E01 1080p WEB", Category: "5040", Seeders: 3},
		{ID: 6, Title: "Space Saga Rebels S02E04 720p WEB", Category: "5030", Seeders: 9},
		{ID: 7, Title: "Space Saga Soundtrack FLAC", Category: "3040", Seeders: 2},
	}
	groups := groupReleases(releases)
	if len(groups) != 4 {
		t.Fatalf("groups = %d, want 4 (two films apart by year, a series, the music): %+v", len(groups), groups)
	}
	film := groups[0]
	if film.Kind != groupKindMovie || film.Year != 1977 || film.Count != 3 {
		t.Fatalf("first group = %+v, want the 1977 film with 3 copies", film)
	}
	// A copy someone shares beats a higher resolution nobody shares; among
	// shared copies the higher resolution wins over more seeders.
	if film.Rows[0].ID != 2 || film.Rows[1].ID != 1 || film.Rows[2].ID != 3 {
		t.Fatalf("film copies = %d,%d,%d, want 2,1,3", film.Rows[0].ID, film.Rows[1].ID, film.Rows[2].ID)
	}
	if groups[1].Kind != groupKindMovie || groups[1].Year != 1980 {
		t.Fatalf("second group = %+v, want the 1980 film", groups[1])
	}
	series := groups[2]
	if series.Kind != groupKindSeries || series.Count != 2 || series.SeasonsText != "1, 2" {
		t.Fatalf("series group = %+v, want two copies over seasons 1, 2", series)
	}
	if groups[3].Kind != groupKindOther {
		t.Fatalf("music group kind = %q, want other", groups[3].Kind)
	}
	counts := groupKindCounts(groups)
	if counts["all"] != 4 || counts[groupKindMovie] != 2 || counts[groupKindSeries] != 1 || counts[groupKindOther] != 1 {
		t.Fatalf("counts = %v", counts)
	}
}

func TestTitleWordsKeepsRomanNumerals(t *testing.T) {
	if got := titleWords("space saga episode ii"); got != "Space Saga Episode II" {
		t.Fatalf("titleWords = %q", got)
	}
}

// With a query the page opens on the title view: one group per title with the
// other copies closed, the kind buttons and the switch to the release view.
func TestReleasesTitleViewIsTheDefaultWithAQuery(t *testing.T) {
	env := newTestEnv(t)
	insertSearchRelease(t, env.store, "Space Saga 1977 1080p", "2040")
	insertSearchRelease(t, env.store, "Space Saga 1977 720p", "2040")
	insertSearchRelease(t, env.store, "Space Saga Rebels S01E01 1080p", "5040")

	body := get(t, env.handler, "/releases?q=space+saga").Body.String()
	for _, want := range []string{`class="rgroup" data-kind="movie"`, `class="rgroup" data-kind="series"`, `data-group-toggle`, `data-kind-pick="movie"`, `data-view="releases"`, ` hidden data-more`} {
		if !strings.Contains(body, want) {
			t.Errorf("title view lacks %q", want)
		}
	}
	flat := get(t, env.handler, "/releases?q=space+saga&view=releases").Body.String()
	if strings.Contains(flat, `class="rgroup"`) || strings.Contains(flat, "data-more") {
		t.Error("the release view still groups the rows")
	}
	if !strings.Contains(flat, "Space Saga 1977 720p") {
		t.Error("the release view lost a row")
	}
	empty := get(t, env.handler, "/releases").Body.String()
	if strings.Contains(empty, `class="rgroup"`) {
		t.Error("without a query the page should stay on the release view")
	}
}

// Send becomes the main action of a row when a download client exists; the
// other actions stay in the row's More menu.
func TestReleasesRowMainActionFollowsTheClient(t *testing.T) {
	env := newTestEnv(t)
	insertSearchRelease(t, env.store, "Space Saga 1977 1080p", "2040")
	before := get(t, env.handler, "/releases?view=releases").Body.String()
	if !strings.Contains(before, `class="btn small primary" href="magnet:`) {
		t.Error("without a client Download should be the main action")
	}
	if _, err := env.store.CreateDownloadClient(context.Background(), store.DownloadClient{
		Name: "qBittorrent", Kind: "qbittorrent", Protocol: "torrent", URL: "http://127.0.0.1:8080", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	after := get(t, env.handler, "/releases?view=releases").Body.String()
	if !strings.Contains(after, `class="btn small primary" type="submit" formaction="/releases/`) {
		t.Error("with a client Send should be the main action")
	}
	for _, want := range []string{`class="row-more"`, `data-copy="magnet:`, "themoviedb", `href="magnet:`} {
		if !strings.Contains(after, want) {
			t.Errorf("the row lost %q", want)
		}
	}
}

func TestReleasesLiveRefreshAnswersJSON(t *testing.T) {
	env := newTestEnv(t)
	token, cookie := csrfFrom(t, env.handler, "/releases")
	recorder := postForm(t, env.handler, "/releases/live-refresh", url.Values{"csrf": {token}, "q": {""}}, cookie)
	var out map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &out); err != nil {
		t.Fatalf("answer is not JSON: %v: %s", err, recorder.Body.String())
	}
	if out["ok"] != false || out["msg"] == "" {
		t.Fatalf("an empty query must be refused with a message: %v", out)
	}
}

func TestGroupNameDropsTechnicalWords(t *testing.T) {
	if got := groupName("star wars episode v the empire strikes back tt0080684 3d hybrid"); got != "star wars episode v the empire strikes back" {
		t.Fatalf("groupName = %q", got)
	}
}

func TestGroupKindReadsSeasonWrittenInFull(t *testing.T) {
	release := store.Release{Title: "Space Saga The Clone Battles / Season: 6 / Episodes: 13 of 13 (2014)", Category: "2000"}
	if kind := groupKind(release, dedupExtract(release.Title)); kind != groupKindSeries {
		t.Fatalf("kind = %q, want series", kind)
	}
}

func TestGroupReleasesIgnoresPunctuationAndRareResolutions(t *testing.T) {
	groups := groupReleases([]store.Release{
		{ID: 1, Title: "Space Saga: The Return (2026) [1080p]", Category: "2000"},
		{ID: 2, Title: "Space Saga The Return 2026 576p WEBRip", Category: "2000"},
	})
	if len(groups) != 1 || groups[0].Count != 2 {
		t.Fatalf("groups = %+v, want one title with two copies", groups)
	}
}
