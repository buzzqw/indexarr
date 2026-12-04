package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/buzzqw/indexarr/internal/definition"
)

// kickass.ws answered 404 on its search path for a whole day while the
// thekat.info base stayed up: a 404 on a search page says the address is gone,
// so the connector must try the next mirror and stay there.
func TestConnectorMovesToTheNextMirrorWhenSearchAnswers404(t *testing.T) {
	var deadHits, mirrorHits atomic.Int32
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deadHits.Add(1)
		http.NotFound(w, r)
	}))
	t.Cleanup(dead.Close)
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mirrorHits.Add(1)
		if r.URL.Path != "/search" {
			http.NotFound(w, r)
			return
		}
		writeBody(t, w, []byte(`<html><body><table><tr><td><a href="/t/1">Mirror Release</a></td></tr></table></body></html>`))
	}))
	t.Cleanup(mirror.Close)

	connector := newMirrorTestConnector(t, dead.URL+"/", mirror.URL+"/")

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
	if deadHits.Load() != 1 {
		t.Errorf("dead address hits = %d, want 1", deadHits.Load())
	}
	if mirrorHits.Load() != 3 {
		t.Errorf("mirror hits = %d, want 3", mirrorHits.Load())
	}
}

// A 404 on a page that is not a search says the single release is gone, not
// the address: another mirror would serve the same missing page, so the
// connector must not move.
func TestConnectorKeepsItsMirrorWhenAPlainRequestAnswers404(t *testing.T) {
	var mirrorHits atomic.Int32
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	t.Cleanup(dead.Close)
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mirrorHits.Add(1)
		writeBody(t, w, []byte(`<html>mirror</html>`))
	}))
	t.Cleanup(mirror.Close)

	connector := newMirrorTestConnector(t, dead.URL+"/", mirror.URL+"/")
	request, err := http.NewRequest(http.MethodGet, dead.URL+"/details/1", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	response, err := connector.do(context.Background(), request)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	if response.Status != http.StatusNotFound {
		t.Errorf("status = %d, want 404", response.Status)
	}
	if connector.mirror.Load() != 0 {
		t.Errorf("mirror = %d, want 0", connector.mirror.Load())
	}
	if mirrorHits.Load() != 0 {
		t.Errorf("mirror hits = %d, want 0", mirrorHits.Load())
	}
}

func newMirrorTestConnector(t *testing.T, urls ...string) *DefinitionConnector {
	t.Helper()
	quoted := make([]string, 0, len(urls))
	for _, address := range urls {
		quoted = append(quoted, `"`+address+`"`)
	}
	def, err := definition.Parse([]byte(`schema: 1
meta:
  id: mirror-search-test
  name: Mirror search test
  type: public
  protocol: torrent
  urls: [` + strings.Join(quoted, ", ") + `]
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
	return connector
}
