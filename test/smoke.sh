#!/usr/bin/env bash
# Smoke test of the running instance, the check AGENTS.md asks for after every
# rebuild and restart: /healthz answers "ok", the version it reports and the
# one shown in the web UI both match the commit of this working tree, and the
# main pages answer 200.
#
# Usage: test/smoke.sh [base URL]      (default http://127.0.0.1:8788)
#
# It only sends GET requests to the local instance and never prints secrets.
set -euo pipefail

BASE="${1:-http://127.0.0.1:8788}"
REPO="$(cd "$(dirname "$0")/.." && pwd)"
fail=0

check() { # name, condition result (0 = ok), detail
	if [ "$2" -eq 0 ]; then
		printf 'ok    %s\n' "$1"
	else
		printf 'FAIL  %s: %s\n' "$1" "$3"
		fail=1
	fi
}

health="$(curl -fsS --max-time 10 "$BASE/healthz" 2>/dev/null || true)"
status="$(printf '%s' "$health" | python3 -c 'import json,sys
try: print(json.load(sys.stdin).get("status",""))
except Exception: print("")')"
version="$(printf '%s' "$health" | python3 -c 'import json,sys
try: print(json.load(sys.stdin).get("version",""))
except Exception: print("")')"
r=0; [ "$status" = "ok" ] || r=1
check "healthz status" $r "got '${status:-no answer}'"

commit="$(git -C "$REPO" rev-parse --short=7 HEAD)"
case "$version" in *"g$commit"*) r=0 ;; *) r=1 ;; esac
check "healthz version is HEAD ($commit)" $r "running '$version'"
case "$version" in *-dirty) r=1 ;; *) r=0 ;; esac
check "build from a clean tree" $r "running '$version'"

ui="$(curl -fsS --max-time 20 "$BASE/" 2>/dev/null || true)"
case "$ui" in *"$version"*) r=0 ;; *) r=1 ;; esac
check "version shown in the UI" $r "the home page does not show '$version'"

for path in / /releases /indexers /activity /settings; do
	code="$(curl -s -o /dev/null -w '%{http_code}' --max-time 30 "$BASE$path" || true)"
	r=0; [ "$code" = "200" ] || r=1
	check "GET $path" $r "HTTP $code"
done

exit "$fail"
