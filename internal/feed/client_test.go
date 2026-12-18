package feed

import (
	"net/http"
	"testing"
)

func TestChallengeDetection(t *testing.T) {
	htmlChallenge := http.Header{"Content-Type": {"text/html; charset=utf-8"}}
	html := []byte(`<html><title>Just a moment...</title><body>cf-chl</body></html>`)
	if !isChallengeResponse(http.StatusForbidden, htmlChallenge, html) {
		t.Error("403 HTML challenge not detected")
	}
	if !isChallengeResponse(http.StatusOK, htmlChallenge, html) {
		t.Error("200 HTML challenge not detected")
	}
	cfHeader := http.Header{"Cf-Mitigated": {"challenge"}}
	if !isChallengeResponse(http.StatusForbidden, cfHeader, []byte("")) {
		t.Error("cf-mitigated not detected")
	}
	xmlError := http.Header{"Content-Type": {"application/xml"}}
	if isChallengeResponse(http.StatusForbidden, xmlError, []byte(`<error description="cloudflare"/>>`)) {
		t.Error("an XML API error was mistaken for a challenge")
	}
}

func TestLocalTarget(t *testing.T) {
	for _, raw := range []string{
		"http://127.0.0.1:9117/api",
		"http://localhost:9117/api",
		"http://[::1]:9117/api",
		"http://192.168.1.10:9117/api",
		"http://prowlarr.local:9117/api",
		"http://10.0.0.5/api",
	} {
		if !isLocalTarget(raw) {
			t.Errorf("%s should be local", raw)
		}
	}
	for _, raw := range []string{
		"https://indexer.example/api",
		"http://8.8.8.8/api",
	} {
		if isLocalTarget(raw) {
			t.Errorf("%s should not be local", raw)
		}
	}
}
