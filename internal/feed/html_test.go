package feed

import (
	"errors"
	"testing"
)

func TestParseRSSHTMLSentinel(t *testing.T) {
	_, err := ParseRSS([]byte(`<!DOCTYPE html><html><head><title>x</title></head></html>`))
	if !errors.Is(err, ErrHTMLPage) {
		t.Fatalf("error = %v, want ErrHTMLPage", err)
	}
	// A valid feed that mentions an HTML tag in its text is not an HTML page.
	feed := `<rss version="2.0"><channel><item><title>How &lt;html&gt; works</title>
		<link>magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567</link></item></channel></rss>`
	if _, err := ParseRSS([]byte(feed)); err != nil {
		t.Fatalf("valid feed rejected: %v", err)
	}
}
