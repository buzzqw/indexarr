#!/usr/bin/env python3
"""First-page A/B between two indexarr builds on fresh copies of a database.

The check AGENTS.md asks for before a change to search, fusion, cache or live
search ships:

  * a baseline build (default: commit d7837d9) and the build under test (the
    working tree) each answer the same Torznab first-page queries;
  * every instance runs on its own fresh copy of the database, with live
    search switched off and inside a network namespace with no network, so no
    site is contacted and the production database is only read once;
  * two rounds with the ports swapped, so neither build always answers first
    or always gets the warmer port;
  * the number of distinct titles of each query is averaged over the rounds.

Pass: the build under test returns at least 100% of the baseline's distinct
titles in total, and no query falls under 85% of its baseline.

Run it only through indexarr-bench, which removes every process and the work
folder at the end:

    indexarr-bench --name ab --max 45m -- \\
        python3 -I ~/indexarr/test/ab/firstpage_ab.py --repo ~/indexarr

The result is printed; --out also writes it to a file (keep it under
~/indexarr-arrtest/ and delete it with the other bench files).
"""

import argparse
import base64
import json
import os
import shutil
import signal
import socket
import sqlite3
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
import xml.etree.ElementTree as ET

DEFAULT_BASE = "d7837d9"
TORZNAB_PATH = "/api/v2.0/indexers/all/results/torznab/api"
TOTAL_MIN = 1.00
QUERY_MIN = 0.85


def log(message):
    print(message, file=sys.stderr, flush=True)


def run(cmd, **kwargs):
    log("$ " + " ".join(cmd))
    subprocess.run(cmd, check=True, **kwargs)


# --- preparation (outside the network namespace) -------------------------


def describe(path):
    return subprocess.run(["git", "-C", path, "describe", "--tags", "--match", "v[0-9]*", "--always", "--dirty"],
                          capture_output=True, text=True, check=True).stdout.strip()


def go_build(src, out):
    """Build with the version stamped in, so /healthz names the build."""
    env = dict(os.environ, CGO_ENABLED="0")
    flags = f"-s -w -X main.version={describe(src)}"
    run(["go", "build", "-trimpath", "-ldflags", flags, "-o", out, "./cmd/indexarr"], cwd=src, env=env)


def build(repo, ref, workdir, name):
    """Build ref (a commit) or the working tree (ref None) into workdir."""
    out = os.path.join(workdir, "indexarr-" + name)
    if ref is None:
        go_build(repo, out)
        return out
    src = os.path.join(workdir, name + "-src")
    run(["git", "-C", repo, "worktree", "add", "--detach", "--force", src, ref])
    try:
        go_build(src, out)
    finally:
        subprocess.run(["git", "-C", repo, "worktree", "remove", "--force", src], check=False)
        subprocess.run(["git", "-C", repo, "worktree", "prune"], check=False)
    return out


def snapshot(source, target):
    """Copy the live database consistently, opening it read-only."""
    log(f"snapshot of the database into {target}")
    src = sqlite3.connect(f"file:{source}?mode=ro", uri=True)
    dst = sqlite3.connect(target)
    with dst:
        src.backup(dst, pages=4096)
    src.close()
    dst.close()


def read_queries(path):
    queries = []
    with open(path, encoding="utf-8") as handle:
        for line in handle:
            line = line.strip()
            if line and not line.startswith("#"):
                queries.append(line)
    return queries


# --- measurement (inside the network namespace) ---------------------------


def free_port():
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def prepare_copy(snapshot_db, folder):
    os.makedirs(folder, exist_ok=True)
    db = os.path.join(folder, "indexarr.db")
    shutil.copyfile(snapshot_db, db)
    conn = sqlite3.connect(db)
    with conn:
        conn.execute(
            "INSERT INTO settings(key, value) VALUES('torznab_live_search', '0') "
            "ON CONFLICT(key) DO UPDATE SET value = excluded.value")
    api_key = conn.execute("SELECT value FROM settings WHERE key = 'api_key'").fetchone()
    conn.close()
    return db, (api_key[0] if api_key else "")


def start(binary, folder, db, port):
    config = os.path.join(folder, "indexarr.json")
    with open(config, "w", encoding="utf-8") as handle:
        json.dump({"listen": f"127.0.0.1:{port}", "db_path": db, "log_level": "warn",
                   "vault_key_path": os.path.join(folder, "vault.key")}, handle)
    env = dict(os.environ)
    # A key of its own and a home of its own: the instance can never read or
    # create the real vault key.
    env["HOME"] = folder
    env["XDG_CONFIG_HOME"] = os.path.join(folder, ".config")
    env["INDEXARR_MASTER_KEY"] = base64.b64encode(os.urandom(32)).decode()
    env.pop("INDEXARR_MASTER_KEY_FILE", None)
    logfile = open(os.path.join(folder, "indexarr.log"), "w", encoding="utf-8")
    proc = subprocess.Popen(
        [binary, "-config", config, "-db", db, "-listen", f"127.0.0.1:{port}"],
        cwd=folder, env=env, stdout=logfile, stderr=subprocess.STDOUT)
    return proc, logfile


def wait_healthy(port, proc, timeout=300):
    deadline = time.time() + timeout
    url = f"http://127.0.0.1:{port}/healthz"
    while time.time() < deadline:
        if proc.poll() is not None:
            raise RuntimeError(f"instance on port {port} exited with {proc.returncode}")
        try:
            with urllib.request.urlopen(url, timeout=5) as response:
                if response.status == 200:
                    return json.loads(response.read() or b"{}")
        except (urllib.error.URLError, ConnectionError, TimeoutError, json.JSONDecodeError):
            pass
        time.sleep(1)
    raise RuntimeError(f"instance on port {port} not healthy after {timeout}s")


def first_page(port, api_key, query, limit):
    params = urllib.parse.urlencode({"t": "search", "q": query, "limit": limit, "apikey": api_key})
    url = f"http://127.0.0.1:{port}{TORZNAB_PATH}?{params}"
    started = time.time()
    with urllib.request.urlopen(url, timeout=120) as response:
        body = response.read()
    elapsed = time.time() - started
    root = ET.fromstring(body)
    titles = {item.findtext("title", "").strip() for item in root.iter("item")}
    titles.discard("")
    total = None
    for element in root.iter():
        if element.tag.endswith("response") and "total" in element.attrib:
            total = int(element.attrib["total"])
    return len(titles), total, elapsed


def rss_mib(pid):
    try:
        with open(f"/proc/{pid}/status", encoding="utf-8") as handle:
            for line in handle:
                if line.startswith("VmRSS:"):
                    return int(line.split()[1]) / 1024
    except OSError:
        pass
    return 0.0


def stop(proc, logfile):
    if proc.poll() is None:
        proc.send_signal(signal.SIGTERM)
        try:
            proc.wait(timeout=30)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()
    logfile.close()


def measure(args):
    # Loopback is down in a fresh network namespace.
    subprocess.run(["ip", "link", "set", "lo", "up"], check=False)
    queries = read_queries(args.queries)
    binaries = {"base": args.base_bin, "new": args.new_bin}
    results = {name: {q: [] for q in queries} for name in binaries}
    totals = {name: {q: [] for q in queries} for name in binaries}
    rss = {name: [] for name in binaries}
    ports = [free_port(), free_port()]
    for round_index in range(args.rounds):
        order = ["base", "new"] if round_index % 2 == 0 else ["new", "base"]
        running = {}
        try:
            for slot, name in enumerate(order):
                folder = os.path.join(args.workdir, f"round{round_index + 1}-{name}")
                db, api_key = prepare_copy(args.snapshot, folder)
                proc, logfile = start(binaries[name], folder, db, ports[slot])
                running[name] = (proc, logfile, ports[slot], api_key)
            for name, (proc, _, port, _) in running.items():
                health = wait_healthy(port, proc)
                log(f"round {round_index + 1}: {name} on port {port}, version {health.get('version', '?')}")
            for query in queries:
                for name in order:
                    proc, _, port, api_key = running[name]
                    count, total, _ = first_page(port, api_key, query, args.limit)
                    results[name][query].append(count)
                    totals[name][query].append(total)
            for name, (proc, _, _, _) in running.items():
                rss[name].append(rss_mib(proc.pid))
        finally:
            for proc, logfile, _, _ in running.values():
                stop(proc, logfile)
    report = build_report(queries, results, totals, rss, args)
    print(report["text"])
    if args.out:
        with open(args.out, "w", encoding="utf-8") as handle:
            handle.write(report["text"] + "\n")
            handle.write(json.dumps(report["data"], indent=2) + "\n")
    return 0 if report["data"]["pass"] else 1


def build_report(queries, results, totals, rss, args):
    def avg(values):
        return sum(values) / len(values) if values else 0.0

    def avg_total(values):
        known = [v for v in values if v is not None]
        return "?" if not known else f"{avg(known):.0f}"

    rows, low = [], []
    base_sum = new_sum = 0.0
    for query in queries:
        base = avg(results["base"][query])
        new = avg(results["new"][query])
        base_sum += base
        new_sum += new
        ratio = (new / base) if base else (1.0 if new == 0 else float("inf"))
        if base and ratio < QUERY_MIN:
            low.append(query)
        rows.append((query, base, new, ratio, avg_total(totals["base"][query]), avg_total(totals["new"][query])))
    total_ratio = (new_sum / base_sum) if base_sum else 1.0
    passed = total_ratio >= TOTAL_MIN and not low
    lines = [
        f"First-page A/B: base {args.base_ref} vs new {args.new_ref}, {args.rounds} rounds, ports swapped, live search off, no network",
        "",
        f"{'query':45} {'base':>7} {'new':>7} {'ratio':>7}   {'total base':>10} {'total new':>10}",
    ]
    for query, base, new, ratio, tb, tn in rows:
        shown = "—" if ratio == float("inf") else f"{ratio * 100:.0f}%"
        lines.append(f"{query[:45]:45} {base:7.1f} {new:7.1f} {shown:>7}   {tb:>10} {tn:>10}")
    lines += [
        "",
        f"distinct titles: base {base_sum:.1f}, new {new_sum:.1f} -> {total_ratio * 100:.1f}% (need >= {TOTAL_MIN * 100:.0f}%)",
        f"queries under {QUERY_MIN * 100:.0f}%: {', '.join(low) if low else 'none'}",
        f"RSS after each round (MiB): base {', '.join(f'{v:.1f}' for v in rss['base'])}; new {', '.join(f'{v:.1f}' for v in rss['new'])}",
        f"RESULT: {'PASS' if passed else 'FAIL'}",
    ]
    data = {
        "base": args.base_ref, "new": args.new_ref, "rounds": args.rounds,
        "total_ratio": total_ratio, "low_queries": low, "pass": passed,
        "queries": [{"query": q, "base": b, "new": n} for q, b, n, _, _, _ in rows],
        "rss_mib": rss,
    }
    return {"text": "\n".join(lines), "data": data}


# --- entry point ---------------------------------------------------------------


def main():
    here = os.path.dirname(os.path.abspath(__file__))
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--repo", default=os.path.abspath(os.path.join(here, "..", "..")))
    parser.add_argument("--base", default=DEFAULT_BASE, help="baseline commit (default %(default)s)")
    parser.add_argument("--db", help="database to copy (default <repo>/data/indexarr.db)")
    parser.add_argument("--queries", default=os.path.join(here, "queries.txt"))
    parser.add_argument("--rounds", type=int, default=2)
    parser.add_argument("--limit", type=int, default=100)
    parser.add_argument("--workdir", default=os.environ.get("INDEXARR_BENCH_DIR", ""),
                        help="work folder (default $INDEXARR_BENCH_DIR, set by indexarr-bench)")
    parser.add_argument("--out", help="also write the result to this file")
    # Internal: the measurement phase, re-executed inside the namespace.
    parser.add_argument("--phase", default="prepare", help=argparse.SUPPRESS)
    parser.add_argument("--snapshot", help=argparse.SUPPRESS)
    parser.add_argument("--base-bin", help=argparse.SUPPRESS)
    parser.add_argument("--new-bin", help=argparse.SUPPRESS)
    parser.add_argument("--base-ref", help=argparse.SUPPRESS)
    parser.add_argument("--new-ref", help=argparse.SUPPRESS)
    args = parser.parse_args()

    if args.phase == "measure":
        return measure(args)

    if not args.workdir:
        parser.error("no work folder: run through indexarr-bench or pass --workdir")
    bench_root = os.path.realpath(os.path.expanduser("~/indexarr-arrtest"))
    workdir = os.path.realpath(args.workdir)
    if not workdir.startswith(bench_root + os.sep):
        parser.error(f"the work folder must be under {bench_root} (not /tmp, not the repository)")
    os.makedirs(workdir, exist_ok=True)
    repo = os.path.realpath(args.repo)
    db = args.db or os.path.join(repo, "data", "indexarr.db")
    if not os.path.exists(db):
        parser.error(f"database not found: {db}")
    if args.rounds < 2 or args.rounds % 2:
        parser.error("--rounds must be even and at least 2: the ports are swapped between rounds")

    new_ref = describe(repo)
    base_bin = build(repo, args.base, workdir, "base")
    new_bin = build(repo, None, workdir, "new")
    snap = os.path.join(workdir, "snapshot.db")
    snapshot(db, snap)

    cmd = ["unshare", "-rn", sys.executable, "-I", os.path.abspath(__file__),
           "--phase", "measure", "--workdir", workdir, "--snapshot", snap,
           "--base-bin", base_bin, "--new-bin", new_bin,
           "--base-ref", args.base, "--new-ref", new_ref,
           "--queries", os.path.abspath(args.queries),
           "--rounds", str(args.rounds), "--limit", str(args.limit)]
    if args.out:
        cmd += ["--out", os.path.abspath(args.out)]
    log("measuring inside a network namespace without network")
    return subprocess.run(cmd).returncode


if __name__ == "__main__":
    sys.exit(main())
