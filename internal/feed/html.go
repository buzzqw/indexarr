package feed

import (
	"errors"
	"strings"
)

// ErrHTMLPage is returned when an indexer or feed URL answers with an HTML
// page instead of RSS/Atom XML.
var ErrHTMLPage = errors.New("input is an HTML page, not an RSS/Atom feed")

// LooksLikeHTML reports whether data is an HTML document rather than XML. It
// checks the document root, not the mere presence of "<html": a valid feed can
// mention an escaped HTML tag in a title or description.
func LooksLikeHTML(data []byte) bool {
	sample := data
	if len(sample) > 4096 {
		sample = sample[:4096]
	}
	text := strings.ToLower(strings.TrimSpace(string(sample)))
	text = strings.TrimPrefix(text, "\xef\xbb\xbf")
	if strings.HasPrefix(text, "<?xml") {
		if end := strings.Index(text, "?>"); end >= 0 {
			text = strings.TrimSpace(text[end+2:])
		}
	}
	for strings.HasPrefix(text, "<!--") {
		end := strings.Index(text, "-->")
		if end < 0 {
			break
		}
		text = strings.TrimSpace(text[end+3:])
	}
	return strings.HasPrefix(text, "<!doctype html") ||
		strings.HasPrefix(text, "<html") ||
		strings.HasPrefix(text, "<head") ||
		strings.HasPrefix(text, "<body")
}
