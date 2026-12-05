#!/usr/bin/env bash
# Docker test kit: builds the image from this working tree, starts it on a
# throw-away volume and network, checks it answers like the native build, and
# removes everything it created.
#
# Usage: test/docker/docker-test.sh all | build | up | check | down
#
#   all    build, up, check, then down (down runs even when a step fails)
#   down   removes the container, volume, network and every image the kit
#          built or pulled, then verifies nothing is left
#
# Docker tests run only when the user asks for them (AGENTS.md). Images that
# existed before the first `build` are kept; the list is saved in the state
# file below so `down` removes only what the kit added.
set -euo pipefail

REPO="$(cd "$(dirname "$0")/../.." && pwd)"
NAME="indexarr-test"
VOLUME="indexarr-test-data"
NETWORK="indexarr-test-net"
PORT="${INDEXARR_TEST_PORT:-18788}"
STATE_DIR="${INDEXARR_BENCH_DIR:-$HOME/indexarr-arrtest}/docker-test"
STATE="$STATE_DIR/images-before.txt"
COMMIT="$(git -C "$REPO" rev-parse --short=7 HEAD)"
VERSION="$(git -C "$REPO" describe --tags --match 'v[0-9]*' --always --dirty 2>/dev/null || echo "$COMMIT")"
TAG="$NAME:$COMMIT"
BASE_IMAGES=(golang:1.26-alpine alpine:3.21)

say() { printf '[docker-test] %s\n' "$*" >&2; }

image_ids() { docker images -q --no-trunc | sort -u; }

build() {
	mkdir -p "$STATE_DIR"
	if [ ! -f "$STATE" ]; then
		image_ids >"$STATE"
		for ref in "${BASE_IMAGES[@]}"; do
			if docker image inspect "$ref" >/dev/null 2>&1; then
				echo "keep-ref $ref" >>"$STATE"
			fi
		done
	fi
	say "building $TAG ($VERSION)"
	docker build --label "$NAME=1" \
		--build-arg "VERSION=$VERSION" --build-arg "COMMIT=$COMMIT" \
		--build-arg "BUILD_DATE=$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
		-t "$TAG" "$REPO"
}

up() {
	docker network inspect "$NETWORK" >/dev/null 2>&1 || docker network create --label "$NAME=1" "$NETWORK" >/dev/null
	docker volume inspect "$VOLUME" >/dev/null 2>&1 || docker volume create --label "$NAME=1" "$VOLUME" >/dev/null
	docker rm -f "$NAME" >/dev/null 2>&1 || true
	say "starting $NAME on 127.0.0.1:$PORT"
	docker run -d --name "$NAME" --label "$NAME=1" --network "$NETWORK" \
		-p "127.0.0.1:$PORT:8788" -e INDEXARR_LISTEN=":8788" \
		-v "$VOLUME:/data" --read-only --tmpfs /tmp:size=64m \
		--security-opt no-new-privileges:true --cap-drop ALL \
		"$TAG" >/dev/null
}

check() {
	local base="http://127.0.0.1:$PORT" fail=0 code version
	for _ in $(seq 1 60); do
		if curl -fsS --max-time 3 "$base/healthz" >/dev/null 2>&1; then
			break
		fi
		sleep 1
	done
	version="$(curl -fsS --max-time 5 "$base/healthz" | python3 -c 'import json,sys; print(json.load(sys.stdin).get("version",""))' 2>/dev/null || true)"
	if [ "$version" = "$VERSION" ]; then
		say "ok    /healthz reports $version"
	else
		say "FAIL  /healthz version '$version', want '$VERSION'"
		fail=1
	fi
	for path in / /releases /indexers /settings; do
		code="$(curl -s -o /dev/null -w '%{http_code}' --max-time 20 "$base$path" || true)"
		if [ "$code" = "200" ]; then
			say "ok    GET $path"
		else
			say "FAIL  GET $path: HTTP $code"
			fail=1
		fi
	done
	if [ "$(docker inspect -f '{{.Config.User}}' "$NAME")" = "indexarr" ]; then
		say "ok    runs as the unprivileged user"
	else
		say "FAIL  the container does not run as indexarr"
		fail=1
	fi
	return "$fail"
}

down() {
	docker rm -f "$NAME" >/dev/null 2>&1 || true
	docker volume rm -f "$VOLUME" >/dev/null 2>&1 || true
	docker network rm "$NETWORK" >/dev/null 2>&1 || true
	# Every image of the kit, then whatever appeared since the first build
	# (the base images pulled for it, dangling layers of the build).
	docker images -q --filter "label=$NAME=1" | sort -u | xargs -r docker rmi -f >/dev/null 2>&1 || true
	if [ -f "$STATE" ]; then
		comm -13 <(grep -v '^keep-ref ' "$STATE") <(image_ids) | xargs -r docker rmi -f >/dev/null 2>&1 || true
		for ref in "${BASE_IMAGES[@]}"; do
			if ! grep -qx "keep-ref $ref" "$STATE"; then
				docker rmi -f "$ref" >/dev/null 2>&1 || true
			fi
		done
		rm -f "$STATE"
		rmdir "$STATE_DIR" 2>/dev/null || true
	fi
	verify_clean
}

verify_clean() {
	local left=0
	[ -z "$(docker ps -aq --filter "label=$NAME=1")" ] || { say "left: containers"; left=1; }
	[ -z "$(docker volume ls -q --filter "label=$NAME=1")" ] || { say "left: volumes"; left=1; }
	[ -z "$(docker network ls -q --filter "label=$NAME=1")" ] || { say "left: networks"; left=1; }
	[ -z "$(docker images -q --filter "label=$NAME=1")" ] || { say "left: images"; left=1; }
	if [ "$left" -eq 0 ]; then
		say "clean: no container, volume, network or image of the kit is left"
	fi
	return "$left"
}

case "${1:-}" in
all)
	trap down EXIT
	build
	up
	check
	;;
build) build ;;
up) up ;;
check) check ;;
down) down ;;
*)
	sed -n '2,15p' "$0"
	exit 2
	;;
esac
