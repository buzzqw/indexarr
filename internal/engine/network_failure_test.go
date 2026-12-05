package engine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buzzqw/indexarr/internal/definition"
)

func networkFailureConnector(t *testing.T, baseURL string) *DefinitionConnector {
	t.Helper()
	def, err := definition.Parse([]byte(`schema: 1
meta:
  id: network-failure
  name: Network failure
  type: public
  protocol: torrent
  urls:
    - ` + baseURL + `
capabilities:
  search: [q]
search:
  request:
    get: /search
  response:
    type: html
    rows: { selector: "tr" }
    fields:
      title: { selector: "a" }
`))
	if err != nil {
		t.Fatalf("parse definition: %v", err)
	}
	connector, err := NewDefinitionConnector(DefinitionConfig{
		Indexer:    IndexerRef{Slug: def.Meta.ID, Name: def.Meta.Name},
		Definition: def,
		Transport:  NewTransport(TransportConfig{AllowPrivate: true}),
	})
	if err != nil {
		t.Fatalf("NewDefinitionConnector: %v", err)
	}
	return connector
}

// "request failed" alone hid why thirteen TorrentGalaxy sources failed every
// run (the domain no longer resolves). The cause is named, the host is not.
func TestRequestErrorNamesTheNetworkFailure(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := listener.Addr().String()
	_ = listener.Close()

	cases := []struct {
		name, baseURL, want string
	}{
		{"refused", "http://" + closed + "/", "connection refused"},
		{"dns", "http://indexarr-test.invalid/", "host"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			connector := networkFailureConnector(t, tc.baseURL)
			_, err := connector.Search(context.Background(), SearchRequest{Mode: ModeSearch, Query: "test"})
			if err == nil {
				t.Fatal("Search succeeded against an unreachable site")
			}
			text := err.Error()
			if !strings.Contains(text, tc.want) && !strings.Contains(text, "name resolution") {
				t.Errorf("error = %q, want it to name %q", text, tc.want)
			}
			if strings.Contains(text, "indexarr-test.invalid") || strings.Contains(text, closed) {
				t.Errorf("error leaks the address: %q", text)
			}
		})
	}
}

// A resolver that misses its own deadline reports I/O timeout and also
// satisfies context.DeadlineExceeded. Reading that as "the site is too slow"
// sent the operator to the wrong place: the name never resolved.
func TestRequestErrorNamesAResolverTimeout(t *testing.T) {
	connector := &DefinitionConnector{}
	resolveErr := fmt.Errorf("engine: resolve %q: %w", "extto.org",
		&net.DNSError{Err: "i/o timeout", Name: "extto.org", IsTimeout: true})
	err := connector.requestError(resolveErr)
	if !strings.Contains(err.Error(), "name resolution failed") {
		t.Errorf("resolver timeout = %q, want a name resolution failure", err)
	}
	if strings.Contains(err.Error(), "timed out") {
		t.Errorf("resolver timeout = %q, want it not to blame the site", err)
	}
	// A request that really ran out of time keeps its own cause.
	timeout := connector.requestError(fmt.Errorf("engine: request extto.org: %w", context.DeadlineExceeded))
	if !strings.Contains(timeout.Error(), "request timed out") {
		t.Errorf("request timeout = %q, want request timed out", timeout)
	}
}

// TorrentGalaxy lost torrentgalaxy.one on 2026-10-28 while the mirror
// torrentgalaxy.info kept the same pages: with only meta.urls[0] in use every
// run failed. A dead address moves the connector to the next one and it stays
// there.
func TestConnectorMovesToTheNextMirrorWhenTheDomainIsGone(t *testing.T) {
	var hits atomic.Int32
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/search" {
			http.NotFound(w, r)
			return
		}
		writeBody(t, w, []byte(`<html><body><table><tr><td><a href="/t/1">Mirror Release</a></td></tr></table></body></html>`))
	}))
	t.Cleanup(mirror.Close)

	def, err := definition.Parse([]byte(`schema: 1
meta:
  id: mirror-test
  name: Mirror test
  type: public
  protocol: torrent
  urls:
    - http://indexarr-dead.invalid/
    - ` + mirror.URL + `/
capabilities:
  search: [q]
search:
  request:
    get: /search
  response:
    type: html
    rows: { selector: "tr" }
    fields:
      title: { selector: "a" }
      details: { selector: "a", attr: href, type: url }
`))
	if err != nil {
		t.Fatalf("parse definition: %v", err)
	}
	connector, err := NewDefinitionConnector(DefinitionConfig{
		Indexer:    IndexerRef{Slug: def.Meta.ID, Name: def.Meta.Name},
		Definition: def,
		Transport:  NewTransport(TransportConfig{AllowPrivate: true}),
	})
	if err != nil {
		t.Fatalf("NewDefinitionConnector: %v", err)
	}
	for round := 0; round < 3; round++ {
		items, err := connector.Search(context.Background(), SearchRequest{Mode: ModeSearch, Query: "release"})
		if err != nil {
			t.Fatalf("round %d: Search: %v", round, err)
		}
		if len(items) != 1 || items[0].Title != "Mirror Release" {
			t.Fatalf("round %d: items = %+v", round, items)
		}
		if !strings.HasPrefix(items[0].DetailsURL, mirror.URL) {
			t.Errorf("round %d: details = %q, want the mirror", round, items[0].DetailsURL)
		}
	}
	if connector.mirror.Load() != 1 {
		t.Errorf("mirror = %d, want 1", connector.mirror.Load())
	}
	if hits.Load() != 3 {
		t.Errorf("mirror hits = %d, want 3", hits.Load())
	}
}

// A connector that moved to a mirror goes back to the first address when the
// mirror dies too, and a Cloudflare "origin is down" page (521) counts as a
// dead address.
func TestConnectorGoesAroundTheMirrorsWhenTheOriginIsDown(t *testing.T) {
	var firstDown atomic.Bool
	firstDown.Store(true)
	page := []byte(`<html><body><table><tr><td><a href="/t/1">Release</a></td></tr></table></body></html>`)
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if firstDown.Load() {
			w.WriteHeader(521)
			return
		}
		writeBody(t, w, page)
	}))
	t.Cleanup(first.Close)
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeBody(t, w, page)
	}))

	def, err := definition.Parse([]byte(`schema: 1
meta:
  id: mirror-circle
  name: Mirror circle
  type: public
  protocol: torrent
  urls:
    - ` + first.URL + `/
    - ` + second.URL + `/
capabilities:
  search: [q]
search:
  request:
    get: /search
  response:
    type: html
    rows: { selector: "tr" }
    fields:
      title: { selector: "a" }
      details: { selector: "a", attr: href, type: url }
`))
	if err != nil {
		t.Fatalf("parse definition: %v", err)
	}
	connector, err := NewDefinitionConnector(DefinitionConfig{
		Indexer:    IndexerRef{Slug: def.Meta.ID, Name: def.Meta.Name},
		Definition: def,
		Transport:  NewTransport(TransportConfig{AllowPrivate: true}),
	})
	if err != nil {
		t.Fatalf("NewDefinitionConnector: %v", err)
	}
	search := func(want string) {
		t.Helper()
		items, err := connector.Search(context.Background(), SearchRequest{Mode: ModeSearch, Query: "release"})
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		if len(items) != 1 || !strings.HasPrefix(items[0].DetailsURL, want) {
			t.Fatalf("items = %+v, want details on %s", items, want)
		}
	}
	search(second.URL)
	if connector.mirror.Load() != 1 {
		t.Fatalf("mirror = %d, want 1 after a 521", connector.mirror.Load())
	}
	firstDown.Store(false)
	second.Close()
	search(first.URL)
	if connector.mirror.Load() != 0 {
		t.Errorf("mirror = %d, want 0 after the mirror died", connector.mirror.Load())
	}
}

// circleConnector builds a connector on two local addresses with a breaker
// that opens at the first failure, the worst case for a dead first address.
func circleConnector(t *testing.T, first, second string, clock Clock) *DefinitionConnector {
	t.Helper()
	def, err := definition.Parse([]byte(`schema: 1
meta:
  id: mirror-breaker
  name: Mirror breaker
  type: public
  protocol: torrent
  urls:
    - ` + first + `/
    - ` + second + `/
capabilities:
  search: [q]
search:
  request:
    get: /search
  response:
    type: html
    rows: { selector: "tr" }
    fields:
      title: { selector: "a" }
      details: { selector: "a", attr: href, type: url }
`))
	if err != nil {
		t.Fatalf("parse definition: %v", err)
	}
	connector, err := NewDefinitionConnector(DefinitionConfig{
		Indexer:    IndexerRef{Slug: def.Meta.ID, Name: def.Meta.Name},
		Definition: def,
		Transport:  NewTransport(TransportConfig{AllowPrivate: true, FailureThreshold: 1, Cooldown: time.Minute, Clock: clock}),
	})
	if err != nil {
		t.Fatalf("NewDefinitionConnector: %v", err)
	}
	return connector
}

// A dead first address only opens its own breaker: the indexer's breaker
// sees the whole circle, which worked, so the source never reads as failing,
// also when the dead address gets its half-open probe after the cooldown.
func TestDeadAddressDoesNotOpenTheIndexerBreaker(t *testing.T) {
	page := []byte(`<html><body><table><tr><td><a href="/t/1">Release</a></td></tr></table></body></html>`)
	alive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeBody(t, w, page) }))
	t.Cleanup(alive.Close)
	clock := newDefinitionClock()
	connector := circleConnector(t, "http://indexarr-dead.invalid", alive.URL, clock)
	search := func(round string) {
		t.Helper()
		items, err := connector.Search(context.Background(), SearchRequest{Mode: ModeSearch, Query: "release"})
		if err != nil {
			t.Fatalf("%s: Search: %v", round, err)
		}
		if len(items) != 1 || !strings.HasPrefix(items[0].DetailsURL, alive.URL) {
			t.Fatalf("%s: items = %+v", round, items)
		}
		if state := connector.transport.BreakerState(connector.breakerKey()); state != BreakerClosed {
			t.Fatalf("%s: indexer breaker = %v, want closed", round, state)
		}
	}
	search("first")
	if got := connector.ActiveBaseURL().String(); got != alive.URL+"/" {
		t.Errorf("ActiveBaseURL = %q, want the mirror", got)
	}
	// Back on the dead address after its cooldown: the half-open probe fails,
	// the mirror answers, the indexer breaker stays closed.
	connector.mirror.Store(0)
	clock.Advance(2 * time.Minute)
	search("half-open")
}

// Going around the circle passes a host whose backoff is open (it answered
// 503 with Retry-After) and reaches the address that works.
func TestCircleSkipsAnAddressInHostBackoff(t *testing.T) {
	page := []byte(`<html><body><table><tr><td><a href="/t/1">Release</a></td></tr></table></body></html>`)
	alive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeBody(t, w, page) }))
	t.Cleanup(alive.Close)
	busy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(busy.Close)

	// The per-host backoff is keyed by host name: the live address goes
	// through "localhost" so it is not the 127.0.0.1 host in backoff.
	aliveURL := strings.Replace(alive.URL, "127.0.0.1", "localhost", 1)
	connector := circleConnector(t, aliveURL, busy.URL, newDefinitionClock())
	connector.mirror.Store(1)
	// The 503 is a busy site, not a dead one: no switch on this answer.
	if _, err := connector.Search(context.Background(), SearchRequest{Mode: ModeSearch, Query: "release"}); err == nil {
		t.Fatal("Search on a 503 succeeded")
	}
	items, err := connector.Search(context.Background(), SearchRequest{Mode: ModeSearch, Query: "release"})
	if err != nil {
		t.Fatalf("Search past the backoff: %v", err)
	}
	if len(items) != 1 || !strings.HasPrefix(items[0].DetailsURL, aliveURL) {
		t.Fatalf("items = %+v", items)
	}
	if connector.mirror.Load() != 0 {
		t.Errorf("mirror = %d, want 0", connector.mirror.Load())
	}
}

// A failure none of the named classes covers used to become «request failed»
// with nothing else: 180 TorrentGalaxyClone backfills in a week said only
// that. The cause stays, the address and any credential do not.
func TestRequestErrorKeepsAnUnnamedCauseWithoutTheAddress(t *testing.T) {
	connector := &DefinitionConnector{}
	cases := []struct {
		err       error
		want      string
		forbidden []string
	}{
		{fmt.Errorf("engine: stopped after %d redirects", 10), "stopped after 10 redirects", nil},
		{&url.Error{Op: "Get", URL: "https://tracker.example/dl?passkey=SECRET", Err: errors.New("unsupported protocol scheme \"magnet\"")},
			"unsupported protocol scheme", []string{"SECRET", "tracker.example"}},
		{fmt.Errorf("engine: request tracker.example: %w", errors.New("tls: handshake failure on https://tracker.example/x?passkey=SECRET")),
			"tls: handshake failure", []string{"SECRET", "tracker.example"}},
		{errors.New("weird failure token=abc123"), "weird failure", []string{"abc123"}},
	}
	for _, tc := range cases {
		got := connector.requestError(tc.err).Error()
		if !strings.HasPrefix(got, "request failed: ") || !strings.Contains(got, tc.want) {
			t.Errorf("requestError(%v) = %q, want request failed: …%s…", tc.err, got, tc.want)
		}
		for _, secret := range tc.forbidden {
			if strings.Contains(got, secret) {
				t.Errorf("requestError(%v) = %q leaks %q", tc.err, got, secret)
			}
		}
	}
}

// A release page stored while the connector used a second address must open
// on the first one when that address is gone. TorrentGalaxyClone keeps 8,005
// releases seen on torrentgalaxy.one (NXDOMAIN since 2026-10-28) and their
// pages never moved to torrentgalaxy.info, the first address: the circle left
// the first address out and sent the link to the dead host every time.
func TestDownloadMovesAStoredLinkBackToTheFirstAddress(t *testing.T) {
	var hits atomic.Int32
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/torrent/42" {
			http.NotFound(w, r)
			return
		}
		writeBody(t, w, []byte(`<html><body><a href="magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=Old">m</a></body></html>`))
	}))
	t.Cleanup(live.Close)
	def, err := definition.Parse([]byte(`schema: 1
meta:
  id: first-address
  name: First address
  type: public
  protocol: torrent
  urls:
    - ` + live.URL + `/
    - http://indexarr-old.invalid/
capabilities:
  search: [q]
search:
  request:
    get: /search
  response:
    type: html
    rows: { selector: "tr" }
    fields:
      title: { selector: "a" }
      details: { selector: "a", attr: href, type: url }
download:
  resolve_on: grab
  from: details
  extract:
    - magnet: { selector: 'a[href^="magnet:"]', attr: href }
`))
	if err != nil {
		t.Fatalf("parse definition: %v", err)
	}
	connector, err := NewDefinitionConnector(DefinitionConfig{
		Indexer:    IndexerRef{Slug: def.Meta.ID, Name: def.Meta.Name},
		Definition: def,
		Transport:  NewTransport(TransportConfig{AllowPrivate: true}),
	})
	if err != nil {
		t.Fatalf("NewDefinitionConnector: %v", err)
	}
	payload, err := connector.Download(context.Background(), Item{Title: "Old", DetailsURL: "http://indexarr-old.invalid/torrent/42"})
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if !strings.Contains(payload.Magnet, "0123456789abcdef") {
		t.Fatalf("magnet = %q, want the one of the first address", payload.Magnet)
	}
	if hits.Load() == 0 {
		t.Fatal("the first address was never asked")
	}
}
