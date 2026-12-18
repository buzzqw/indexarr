package logsafe

import (
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/buzzqw/indexarr/internal/smartfeed"
)

var (
	feedSecretPattern = regexp.MustCompile(`(?i)(apikey|api_key|passkey|rsskey|authkey|token|secret)=([^&\s"']+)`)
	urlPattern        = regexp.MustCompile(`(?i)https?://[^\s"'<>]+`)
	// querySecretPattern is the shared credential query matcher used by
	// connector and application error scrubbing: it covers the names every
	// site and client in indexarr has used so far.
	querySecretPattern = regexp.MustCompile(`(?i)([?&](?:api[_-]?key|api[_-]?token|apikey|api_token|passkey|rsskey|authkey|torrent_pass|token|password|passwd|secret|key|pass)=)([^&\s"'<>\\]+)`)
)

// RedactTransport masks credential query parameters and secret-like URL path
// segments in transport error text (net/http includes the URL verbatim).
func RedactTransport(text string) string {
	text = feedSecretPattern.ReplaceAllString(text, "$1=***")
	return urlPattern.ReplaceAllStringFunc(text, redactURLPath)
}

// RedactText makes arbitrary response text safe to store: every known secret
// value is removed first, then the usual URL query parameters and opaque path
// segments are masked. It suits a raw sample body that may quote tracker links
// next to ordinary release metadata.
func RedactText(text string, secrets []string) string {
	for _, secret := range secrets {
		if len(secret) >= 3 {
			text = strings.ReplaceAll(text, secret, "[redacted]")
		}
	}
	return RedactTransport(text)
}

// ReplaceSecrets removes every known secret literal and its common URL-escaped
// forms (longest first) from text, replacing them with marker.
func ReplaceSecrets(text, marker string, secrets ...string) string {
	unique := make(map[string]bool, len(secrets)*4)
	var values []string
	for _, secret := range secrets {
		secret = strings.TrimSpace(secret)
		if secret == "" {
			continue
		}
		for _, candidate := range []string{
			secret,
			url.QueryEscape(secret),
			url.PathEscape(secret),
			url.QueryEscape(url.QueryEscape(secret)),
		} {
			if candidate == "" || unique[candidate] {
				continue
			}
			unique[candidate] = true
			values = append(values, candidate)
		}
	}
	sort.Slice(values, func(i, j int) bool { return len(values[i]) > len(values[j]) })
	for _, value := range values {
		text = strings.ReplaceAll(text, value, marker)
	}
	return text
}

// MaskQueryParameters replaces the values of credential-bearing query
// parameters with marker.
func MaskQueryParameters(text, marker string) string {
	return querySecretPattern.ReplaceAllString(text, "${1}"+marker)
}

func redactURLPath(raw string) string {
	trimmed := strings.TrimRight(raw, ".,;:!?)]}")
	suffix := raw[len(trimmed):]
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return raw
	}
	path, changed := redactPath(parsed.Path)
	if !changed {
		return raw
	}
	parsed.Path = path
	redacted := parsed.String() + suffix
	// url.String escapes the asterisks we use as the mask; the marker is for
	// humans reading a log, so keep it readable instead of percent-encoded.
	redacted = strings.ReplaceAll(redacted, "%2A%2A%2A", "***")
	return strings.ReplaceAll(redacted, "%2a%2a%2a", "***")
}

func redactPath(path string) (string, bool) {
	segments := strings.Split(path, "/")
	changed := false
	for i, segment := range segments {
		if looksLikeSecretPathSegment(segment) {
			segments[i] = "***"
			changed = true
		}
	}
	if !changed {
		return path, false
	}
	return strings.Join(segments, "/"), true
}

// looksLikeSecretPathSegment recognises opaque identifiers (hex keys, rsskeys,
// passkeys) while leaving normal path words and short ids alone.
func looksLikeSecretPathSegment(segment string) bool {
	if len(segment) < 16 {
		// All-uppercase opaque tokens are unusual in ordinary paths and are a
		// common shape for an rsskey embedded by a feed (for example
		// /SYNTHETICRSSKEY/feed.xml). Lower the length threshold only for
		// that shape, so normal words and short ids stay readable.
		if len(segment) < 12 || !allUpperAlphaNumeric(segment) {
			return false
		}
		return true
	}
	digits, letters := false, false
	hexOnly := true
	for _, r := range segment {
		switch {
		case r >= '0' && r <= '9':
			digits = true
		case (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F'):
			letters = true
		case (r >= 'g' && r <= 'z') || (r >= 'G' && r <= 'Z'):
			letters = true
			hexOnly = false
		case r == '-' || r == '_' || r == '~' || r == '+' || r == '=':
			hexOnly = false
		default:
			return false
		}
	}
	if letters && hexOnly {
		return true
	}
	return digits && letters
}

func allUpperAlphaNumeric(segment string) bool {
	letters := false
	for _, r := range segment {
		switch {
		case r >= '0' && r <= '9':
		case r >= 'A' && r <= 'Z':
			letters = true
		default:
			return false
		}
	}
	return letters
}

// IsSensitiveURL reports whether a URL carries credentials in userinfo, a
// secret-like query parameter or an opaque path segment. It is used to decide
// that a URL setting belongs in the vault instead of config_json.
func IsSensitiveURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	if parsed.User != nil {
		return true
	}
	// A MirCrew Smartfeed carries the forum user in `u` and the personal token
	// in `e`. `e` is too short and common to redact for every URL, so the
	// Smartfeed shape decides it.
	if smartfeed.IsSmartfeedURL(raw) {
		return true
	}
	for name := range parsed.Query() {
		if isSensitiveParamName(name) {
			return true
		}
	}
	if _, changed := redactPath(parsed.Path); changed {
		return true
	}
	return false
}

func isSensitiveParamName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "rsskey", "passkey", "apikey", "api_key", "authkey", "key", "token", "secret", "e":
		return true
	}
	return false
}

// RedactURLForDisplay is RedactURL for the UI: sensitive query values and
// opaque path segments become bullets, so the operator can recognise the URL
// without reading its key.
func RedactURLForDisplay(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "[invalid URL]"
	}
	parsed.User = nil
	parsed.Fragment = ""
	if parsed.RawQuery != "" {
		query := parsed.Query()
		smartfeedURL := smartfeed.IsSmartfeedURL(raw)
		for name := range query {
			if isSensitiveParamName(name) || (smartfeedURL && (name == "u" || name == "e")) {
				query.Set(name, "***")
			}
		}
		parsed.RawQuery = query.Encode()
	}
	parsed.Path, _ = redactPath(parsed.Path)
	redacted := parsed.String()
	redacted = strings.ReplaceAll(redacted, "%2A%2A%2A", "••••")
	redacted = strings.ReplaceAll(redacted, "%2a%2a%2a", "••••")
	redacted = strings.ReplaceAll(redacted, "***", "••••")
	return redacted
}

// RedactURL returns a URL that is safe to show in logs or the UI: embedded
// userinfo, the query and long secret-like path segments are removed. The
// source list uses it without exposing rsskeys.
func RedactURL(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "[invalid URL]"
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.Fragment = ""
	parsed.Path, _ = redactPath(parsed.Path)
	redacted := parsed.String()
	redacted = strings.ReplaceAll(redacted, "%2A%2A%2A", "***")
	return strings.ReplaceAll(redacted, "%2a%2a%2a", "***")
}
