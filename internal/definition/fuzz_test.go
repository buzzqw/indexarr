package definition

import (
	"os"
	"path/filepath"
	"testing"
)

// FuzzParse feeds arbitrary bytes to the definition decoder. Definitions are
// YAML uploaded by an operator or imported from the catalog, so the parser is
// the first thing an untrusted or malformed document reaches.
func FuzzParse(f *testing.F) {
	if body, err := os.ReadFile("testdata/example.yaml"); err == nil {
		f.Add(body)
	}
	for _, seed := range []string{
		"",
		"schema: 1",
		"schema: 1\nmeta:\n  id: x\n  name: X\n  type: public\n  protocol: torrent\n  urls: [https://example.test/]\n",
		"schema: 1\nsearch:\n  request:\n    path: /search\n  response:\n    rows:\n      selector: tr\n",
		"a: &a [*a]",
		"---\na: 1\n---\nb: 2\n",
	} {
		f.Add([]byte(seed))
	}
	// A few real catalog definitions exercise the full schema without
	// depending on a fixed fixture list.
	if matches, err := filepath.Glob(filepath.Join("..", "catalog", "definitions", "*.yaml")); err == nil {
		for i, path := range matches {
			if i >= 5 {
				break
			}
			if body, err := os.ReadFile(path); err == nil {
				f.Add(body)
			}
		}
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		def, err := Parse(body)
		if err != nil {
			return
		}
		if def == nil {
			t.Fatal("Parse returned nil definition with nil error")
		}
		if err := def.Validate(); err != nil {
			t.Fatalf("Parse returned a definition that fails Validate: %v", err)
		}
		if def.Meta.ID == "" {
			t.Fatal("valid definition has an empty meta.id")
		}
		_ = Fingerprint(body)
	})
}
