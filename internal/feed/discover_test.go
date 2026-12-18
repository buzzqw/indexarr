package feed

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDiscoverFeeds(t *testing.T) {
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `<html><head>
			<link rel="alternate" type="application/rss+xml" title="Main feed" href="/feed.xml">
		</head><body><a href="/rss/news">News</a></body></html>`)
	}))
	defer page.Close()
	feeds, err := DiscoverFeeds(context.Background(), page.URL, RequestOptions{AllowPrivate: true}, 5*time.Second)
	if err != nil {
		t.Fatalf("DiscoverFeeds: %v", err)
	}
	if len(feeds) != 2 || feeds[0].URL != page.URL+"/feed.xml" || feeds[0].Title != "Main feed" {
		t.Errorf("feeds = %#v", feeds)
	}
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `<rss version="2.0"><channel></channel></rss>`)
	}))
	defer direct.Close()
	feeds, err = DiscoverFeeds(context.Background(), direct.URL, RequestOptions{AllowPrivate: true}, 5*time.Second)
	if err != nil || len(feeds) != 1 || feeds[0].URL != direct.URL {
		t.Errorf("direct feed = %#v, %v", feeds, err)
	}
}

func TestSuggestKind(t *testing.T) {
	cases := map[string]string{
		"https://extto.org/browse/":                  "rss",
		"https://torrentgalaxy.one/get-posts/user:x": "rss",
		"https://corsaro.example/torrent/1":          "rss",
		"https://example.org/feed.xml":               "rss",
		"http://prowlarr:9696":                       "torznab",
		"http://indexer:8080/api":                    "torznab",
	}
	for raw, want := range cases {
		if got := SuggestKind(raw); got != want {
			t.Errorf("SuggestKind(%q) = %q, want %q", raw, got, want)
		}
	}
}
