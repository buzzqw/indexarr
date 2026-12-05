# Test tools

The Go unit and integration tests live next to the code (`go test ./...`).
This folder holds the tools that check a build from the outside.

| Tool | What it checks | When |
| --- | --- | --- |
| [`smoke.sh`](smoke.sh) | the running instance: `/healthz` is `ok`, the version it reports and the one in the web UI match `HEAD` and come from a clean tree, the main pages answer 200 | after every rebuild and restart |
| [`ab/firstpage_ab.py`](ab/firstpage_ab.py) | first-page Torznab answers of the working tree against a baseline commit, on fresh copies of the database | before shipping a change to search, fusion, cache or live search |
| [`docker/docker-test.sh`](docker/docker-test.sh) | the Docker image built from the working tree starts, answers and runs unprivileged | only when a Docker test is asked for |

## Smoke test

```sh
test/smoke.sh                       # default http://127.0.0.1:8788
test/smoke.sh http://host:port
```

It sends only `GET` requests, runs every check and exits non-zero when any
of them failed.

## First-page A/B

```sh
indexarr-bench --name ab --max 45m -- \
    python3 -I ~/indexarr/test/ab/firstpage_ab.py --repo ~/indexarr \
    --out ~/indexarr-arrtest/ab-$(date +%Y%m%d-%H%M).txt
```

- Builds the baseline (`--base`, default `d7837d9`) in a temporary git
  worktree and the working tree, both into the bench folder.
- Copies the database once with the SQLite backup API, opening the live file
  read-only, then gives every instance a fresh copy of that snapshot.
- Each instance runs with live search off (`torznab_live_search=0`), its own
  random vault key and `HOME`, inside a network namespace without network
  (`unshare -rn`): no site is contacted and the real vault key is never read.
- Two rounds (`--rounds`, even) with the ports swapped; the distinct titles of
  each query in [`ab/queries.txt`](ab/queries.txt) are averaged.
- **Pass**: distinct titles at least 100% of the baseline in total, and no
  query under 85% of its baseline. The exit code is 0 on pass, 1 on fail.

The work folder must be under `~/indexarr-arrtest/` (never `/tmp`, which is
RAM): `indexarr-bench` sets `$INDEXARR_BENCH_DIR` and removes it at the end,
with every process. Delete the `--out` file with the other bench files.

## Docker test kit

```sh
test/docker/docker-test.sh all      # build, start, check, remove everything
test/docker/docker-test.sh down     # remove what a partial run left
```

The kit labels everything it creates (`indexarr-test=1`), records the images
present before its first build and, on `down`, removes the container, the
volume, the network and every image it built or pulled, then verifies that
nothing is left. It listens on `127.0.0.1:18788` (`INDEXARR_TEST_PORT`).
