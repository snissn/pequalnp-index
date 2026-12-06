#!/usr/bin/env python3
"""Shallow-clone all frontier AI lab math repositories from repos.json and emit
a resolved SourceSpec JSON manifest for treedb-index build --sources-json."""

import concurrent.futures
import json
import os
import pathlib
import subprocess
import sys
import urllib.request


def gh_get(url: str):
    req = urllib.request.Request(url, headers={
        "Accept": "application/vnd.github+json",
        "User-Agent": "snissn-frontier-math-indexer",
    })
    tok = os.environ.get("GITHUB_TOKEN") or os.environ.get("GH_TOKEN")
    if tok:
        req.add_header("Authorization", f"Bearer {tok}")
    with urllib.request.urlopen(req, timeout=30) as resp:
        return json.loads(resp.read().decode("utf-8"))


def list_org_repos(org: str):
    out = []
    page = 1
    while True:
        batch = gh_get(f"https://api.github.com/orgs/{org}/repos?type=public&per_page=100&page={page}")
        if not batch:
            break
        out.extend(batch)
        if len(batch) < 100:
            break
        page += 1
    return out


def clone_source(src: dict, dest_root: pathlib.Path) -> dict | None:
    repo = src["repo"]
    branch = src.get("branch") or "main"
    target = dest_root / src["id"]
    if target.exists():
        subprocess.run(["rm", "-rf", str(target)], check=True)
    url = f"https://github.com/{repo}.git"
    cmd = ["git", "clone", "--depth=1", "--single-branch", "--branch", branch, "--quiet", url, str(target)]
    res = subprocess.run(cmd, capture_output=True, text=True)
    if res.returncode != 0:
        # Retry without explicit branch (handles master/default branch)
        cmd2 = ["git", "clone", "--depth=1", "--quiet", url, str(target)]
        res2 = subprocess.run(cmd2, capture_output=True, text=True)
        if res2.returncode != 0:
            print(f"[fetch_sources] WARN: failed to clone {repo}: {res2.stderr.strip()}", file=sys.stderr)
            return None
    sha = subprocess.check_output(["git", "-C", str(target), "rev-parse", "HEAD"], text=True).strip()
    resolved = dict(src)
    resolved["dir"] = str(target)
    resolved["commit_sha"] = sha
    print(f"[fetch_sources] cloned {repo} @ {sha[:9]} ({src['lab']}, {src['mode']})", file=sys.stderr)
    return resolved


def main():
    if len(sys.argv) < 4:
        print("Usage: fetch_sources.py <repos.json> <dest_dir> <out_resolved.json>", file=sys.stderr)
        sys.exit(2)
    cfg = json.loads(pathlib.Path(sys.argv[1]).read_text())
    dest_root = pathlib.Path(sys.argv[2]).resolve()
    dest_root.mkdir(parents=True, exist_ok=True)
    out_path = pathlib.Path(sys.argv[3])

    sources = list(cfg.get("sources", []))
    seen_repos = {s["repo"].lower() for s in sources}

    for org_cfg in cfg.get("orgs", []):
        org = org_cfg["org"]
        lab = org_cfg["lab"]
        mode = org_cfg["mode"]
        prefix = org_cfg.get("name_prefix", "")
        langs = {l.lower() for l in org_cfg.get("languages", [])}
        exclude = {e.lower() for e in org_cfg.get("exclude", [])}
        max_decls = org_cfg.get("max_decls_per_file", 0)
        try:
            repos = list_org_repos(org)
        except Exception as e:
            print(f"[fetch_sources] WARN: failed to list org {org}: {e}", file=sys.stderr)
            continue
        for r in repos:
            if r.get("archived") or r.get("fork"):
                continue
            name = r["name"]
            full = r["full_name"]
            if full.lower() in seen_repos or name.lower() in exclude:
                continue
            if prefix and not name.startswith(prefix):
                continue
            if langs and (r.get("language") or "").lower() not in langs:
                continue
            seen_repos.add(full.lower())
            entry = {
                "id": f"{org.lower()}-{name.lower()}",
                "lab": lab,
                "repo": full,
                "branch": r.get("default_branch") or "main",
                "mode": mode,
                "description": r.get("description") or "",
            }
            if max_decls:
                entry["max_decls_per_file"] = max_decls
            sources.append(entry)

    print(f"[fetch_sources] cloning {len(sources)} repositories into {dest_root}...", file=sys.stderr)
    resolved = []
    with concurrent.futures.ThreadPoolExecutor(max_workers=6) as ex:
        futs = [ex.submit(clone_source, s, dest_root) for s in sources]
        for fut in futs:
            item = fut.result()
            if item is not None:
                resolved.append(item)

    out_path.write_text(json.dumps(resolved, indent=2) + "\n")
    print(f"[fetch_sources] wrote {len(resolved)} resolved sources to {out_path}", file=sys.stderr)


if __name__ == "__main__":
    main()
