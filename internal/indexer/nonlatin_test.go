package indexer

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buzzqw/indexarr/internal/store"
)

func TestQueryScript(t *testing.T) {
	cases := map[string]string{
		"FBI International S02":   scriptLatin,
		"Città di Dio 2002":       scriptLatin,
		"营救夜莺 2026":               scriptHan,
		"สิ้น. สุด. 2026":         scriptThai,
		"Гражданин-мститель 2026": scriptCyrillic,
		"스페이스 볼 2 2027":           scriptHangul,
		"रामायणम् 2026":           scriptDevanagari,
		"הנוקמים: דומסדיי 2026":   scriptHebrew,
		"2026":                    scriptNone,
		"":                        scriptNone,
	}
	for query, want := range cases {
		if got := queryScript(query); got != want {
			t.Errorf("queryScript(%q) = %q, want %q", query, got, want)
		}
	}
}

// The automatic choice keeps an alias away from a site that cannot carry it
// and still sends it where it may match: an international site, or a site
// written in that same script.
func TestSkipNonLatinQuery(t *testing.T) {
	cases := []struct {
		choice, language, query string
		skip                    bool
	}{
		{"", "it-IT", "营救夜莺 2026", true},
		{"", "it-IT", "Il commissario Montalbano", false},
		{"", "en-US", "营救夜莺 2026", false},
		{"", "", "营救夜莺 2026", false},
		{"", "ru-RU", "Гражданин-мститель 2026", false},
		{"", "ru-RU", "营救夜莺 2026", true},
		{"", "ja-JP", "封神第三部", false},
		{"", "zh-CN", "营救夜莺 2026", false},
		{"skip", "en-US", "营救夜莺 2026", true},
		{"skip", "en-US", "Dune Part Two", false},
		{"send", "it-IT", "营救夜莺 2026", false},
		{"", "it-IT", "2026", false},
	}
	for _, tc := range cases {
		if got := skipNonLatinQuery(tc.choice, tc.language, tc.query); got != tc.skip {
			t.Errorf("skipNonLatinQuery(%q, %q, %q) = %v, want %v", tc.choice, tc.language, tc.query, got, tc.skip)
		}
	}
	if NonLatinAutoBehaviour("it-IT") != NonLatinAutoSkipsAll ||
		NonLatinAutoBehaviour("en-US") != NonLatinAutoSendsAll ||
		NonLatinAutoBehaviour("ru-RU") != NonLatinAutoOwnScript {
		t.Error("NonLatinAutoBehaviour does not describe the automatic choice")
	}
}

// TestSearchLiveSkipsNonLatinTitles: an Italian site never receives a Chinese
// alias, an international site still does, and "always skip" holds on an
// international site. The skipped indexers appear in the outcome.
func TestSearchLiveSkipsNonLatinTitles(t *testing.T) {
	var italianHits, worldHits, skippedHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/it/search", func(w http.ResponseWriter, r *http.Request) {
		italianHits.Add(1)
		_, _ = w.Write([]byte(liveHTML()))
	})
	mux.HandleFunc("/world/search", func(w http.ResponseWriter, r *http.Request) {
		worldHits.Add(1)
		_, _ = w.Write([]byte(liveHTML()))
	})
	mux.HandleFunc("/never/search", func(w http.ResponseWriter, r *http.Request) {
		skippedHits.Add(1)
		_, _ = w.Write([]byte(liveHTML()))
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	st := newTestStore(t)
	v := newTestVault(t, 17)
	manager := newTestManager(t, st, v)
	withLanguage := func(body, language string) string {
		return strings.Replace(body, "  type: public\n", "  type: public\n  language: "+language+"\n", 1)
	}
	caps := "  search: [q]"
	seedDefinition(t, st, "nl-it", "", withLanguage(liveDefinition("nl-it", server.URL+"/it", caps, ""), "it-IT"))
	seedDefinition(t, st, "nl-world", "", withLanguage(liveDefinition("nl-world", server.URL+"/world", caps, ""), "en-US"))
	seedDefinition(t, st, "nl-never", "", withLanguage(liveDefinition("nl-never", server.URL+"/never", caps, ""), "en-US"))
	itID := createIndexer(t, st, "nl-it", "nl-it", "Italian", "torrent", fmt.Sprintf(`{"url":%q}`, server.URL+"/it"))
	worldID := createIndexer(t, st, "nl-world", "nl-world", "World", "torrent", fmt.Sprintf(`{"url":%q}`, server.URL+"/world"))
	neverID := createIndexer(t, st, "nl-never", "nl-never", "Never", "torrent", fmt.Sprintf(`{"url":%q}`, server.URL+"/never"))
	never, err := st.GetIndexer(context.Background(), neverID)
	if err != nil {
		t.Fatalf("GetIndexer: %v", err)
	}
	never.NonLatin = store.NonLatinSkip
	if err := st.UpdateIndexer(context.Background(), never); err != nil {
		t.Fatalf("UpdateIndexer: %v", err)
	}
	if stored, _ := st.GetIndexer(context.Background(), neverID); stored.NonLatin != store.NonLatinSkip {
		t.Fatalf("stored choice = %q, want %q", stored.NonLatin, store.NonLatinSkip)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := manager.SearchLive(ctx, LiveQuery{Mode: "search", Query: "营救夜莺 2026", Limit: 50})
	if err != nil {
		t.Fatalf("SearchLive: %v", err)
	}
	byID := map[int64]LiveIndexerResult{}
	for _, entry := range result.Indexers {
		byID[entry.IndexerID] = entry
	}
	for _, id := range []int64{itID, neverID} {
		if entry := byID[id]; !entry.Skipped || entry.Err != NonLatinSkipReason {
			t.Errorf("indexer %d outcome = %+v, want skipped for the script", id, entry)
		}
	}
	if entry := byID[worldID]; entry.Skipped || entry.Err != "" {
		t.Errorf("international outcome = %+v, want asked", entry)
	}
	if italianHits.Load() != 0 || skippedHits.Load() != 0 {
		t.Errorf("skipped sites asked: italian %d, always-skip %d", italianHits.Load(), skippedHits.Load())
	}
	if worldHits.Load() == 0 {
		t.Error("the international site was not asked")
	}

	// A Latin title still reaches every site.
	if _, err := manager.SearchLive(ctx, LiveQuery{Mode: "search", Query: "Dune Part Two", Limit: 50}); err != nil {
		t.Fatalf("SearchLive latin: %v", err)
	}
	if italianHits.Load() == 0 || skippedHits.Load() == 0 {
		t.Errorf("a Latin title was not sent: italian %d, always-skip %d", italianHits.Load(), skippedHits.Load())
	}
}
