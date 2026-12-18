package store

import (
	"database/sql/driver"
	"regexp"
	"sync"
	"sync/atomic"

	sqlite "modernc.org/sqlite"
)

// SQLite has no native REGEXP operator. modernc.org/sqlite lets us register a
// package-level scalar function, which the SQL `value REGEXP pattern` syntax
// calls as regexp(pattern, value). Go's regexp is RE2: linear time, no
// catastrophic backtracking.
func init() {
	if err := sqlite.RegisterFunction("regexp", &sqlite.FunctionImpl{
		NArgs:         2,
		Deterministic: true,
		Scalar: func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			if len(args) != 2 {
				return int64(0), nil
			}
			pattern, ok := args[0].(string)
			if !ok {
				return int64(0), nil
			}
			value, ok := args[1].(string)
			if !ok {
				return int64(0), nil
			}
			compiled, err := compileRegex(pattern)
			if err != nil {
				// The web layer compiles and rejects invalid patterns before
				// the query; returning no match is the safe fallback.
				return int64(0), nil
			}
			if compiled.MatchString(value) {
				return int64(1), nil
			}
			return int64(0), nil
		},
	}); err != nil {
		panic("store: register REGEXP function: " + err.Error())
	}
}

// The REGEXP function runs once per row, so the cache hit path must not
// take a lock: a search over a large table used to serialise every row on
// regexCacheMu. sync.Map gives a lock-free load for the common case; the
// size bound is approximate (cleared wholesale past the cap).
var regexCache sync.Map // string -> *regexp.Regexp

var regexCacheSize atomic.Int64

const regexCacheMax = 256

func compileRegex(pattern string) (*regexp.Regexp, error) {
	if compiled, ok := regexCache.Load(pattern); ok {
		return compiled.(*regexp.Regexp), nil
	}
	compiled, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	if regexCacheSize.Add(1) > regexCacheMax {
		regexCache.Range(func(key, _ any) bool {
			regexCache.Delete(key)
			return true
		})
		regexCacheSize.Store(0)
	}
	actual, _ := regexCache.LoadOrStore(pattern, compiled)
	return actual.(*regexp.Regexp), nil
}
