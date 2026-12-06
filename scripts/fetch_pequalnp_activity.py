#!/usr/bin/env python3
"""Fetch OpenGoat Desk open gaps, GitHub Discussions, and GitHub Pull Requests
for open-goat/pequalnp-proofs and write normalized JSONL records for treedb-index.

Coverage note:
  - OpenGoat Desk open gaps: ALL currently posted gaps from https://pequalnp.com/desk/board
  - GitHub Discussions: ALL discussions in open-goat/pequalnp-proofs
  - GitHub Pull Requests: ALL open PRs + the most recent merged/closed PRs
    (default 5,000; does not attempt to paginate all 217k+ historical PRs).
"""

import json
import os
import re
import sys
import time
import urllib.error
import urllib.request

OWNER = "open-goat"
REPO = "pequalnp-proofs"
DESK_BOARD_URL = "https://pequalnp.com/desk/board"
GITHUB_GRAPHQL_URL = "https://api.github.com/graphql"

DEFAULT_MAX_OPEN_PRS = 5000
DEFAULT_MAX_CLOSED_PRS = 5000
DEFAULT_MAX_DISCUSSIONS = 5000


def http_json(url, payload=None, headers=None, retries=4):
    hdrs = {"User-Agent": "pequalnp-treedb-indexer/1.0", "Accept": "application/json"}
    if headers:
        hdrs.update(headers)
    data = None
    if payload is not None:
        data = json.dumps(payload).encode("utf-8")
        hdrs["Content-Type"] = "application/json"

    last_err = None
    for attempt in range(retries):
        req = urllib.request.Request(url, data=data, headers=hdrs)
        try:
            with urllib.request.urlopen(req, timeout=30) as resp:
                return json.loads(resp.read().decode("utf-8"))
        except (urllib.error.URLError, urllib.error.HTTPError, TimeoutError, json.JSONDecodeError) as e:
            last_err = e
            wait = min(2 ** attempt, 10)
            print(f"[fetch_activity] retry {attempt + 1}/{retries} for {url}: {e}", file=sys.stderr)
            time.sleep(wait)
    raise RuntimeError(f"Failed to fetch {url}: {last_err}")


def clean_text(text, max_len=900):
    if not text:
        return ""
    s = re.sub(r"\r\n?", "\n", str(text)).strip()
    s = re.sub(r"\n{3,}", "\n\n", s)
    if len(s) > max_len:
        s = s[: max_len - 1].rstrip() + "…"
    return s


def fmt_reason(reason, offerable):
    if offerable:
        return "Offerable"
    mapping = {
        "pr_open": "PR Open",
        "reserved": "Reserved",
        "at_cap": "At Cap",
        "held_by_desk": "Held by Desk",
        "resting_after_expiry": "Resting",
        "resting_after_submit": "Resting",
        "paused_dead": "Paused",
        "twin_primary_open": "Twin Open",
        "twin_waiting": "Twin Waiting",
        "settled_above": "Settled Above",
        "unsafe_statement": "Unsafe Statement",
    }
    if not reason:
        return "Open"
    return mapping.get(reason, str(reason).replace("_", " ").title())


def fetch_desk_gaps():
    print(f"[fetch_activity] fetching {DESK_BOARD_URL}...", file=sys.stderr)
    board = http_json(DESK_BOARD_URL)
    gaps = board.get("gaps") or []
    records = []
    for g in gaps:
        gid = str(g.get("id") or "").strip()
        if not gid:
            continue
        title = str(g.get("title") or "").strip()
        level = str(g.get("level") or "open").strip()
        kind = str(g.get("kind") or "prove").strip()
        points = g.get("points")
        offerable = bool(g.get("offerable"))
        reason = str(g.get("reason") or "").strip()
        status = fmt_reason(reason, offerable)
        holders = [str(h) for h in (g.get("holders") or []) if h]
        posted_at = str(g.get("posted_at") or "")[:10]

        sig_parts = [status, f"kind: {kind}", f"level: {level}"]
        if isinstance(points, (int, float)) and points > 0:
            sig_parts.append(f"{int(points)} pts")
        if holders:
            sig_parts.append("holders: " + ", ".join(f"@{h}" for h in holders[:4]))
        if posted_at:
            sig_parts.append(f"posted {posted_at}")

        short_title = title if len(title) <= 130 else title[:129].rstrip() + "…"
        doc_lines = []
        if title:
            doc_lines.append(title)
        meta_line = " · ".join(sig_parts)
        if meta_line:
            doc_lines.append(meta_line)

        records.append({
            "name": gid,
            "short": f"{gid}: {short_title}" if short_title else gid,
            "kind": "gap",
            "area": "Open Gaps",
            "subarea": status,
            "module": f"OpenGoat.Desk.{level}",
            "file": f"desk/{gid}",
            "line": int(points) if isinstance(points, (int, float)) else 0,
            "sig": " · ".join(sig_parts),
            "doc": clean_text("\n\n".join(doc_lines), 900),
            "lab": "Open Gaps",
            "repo": f"{OWNER}/{REPO}",
            "url": f"https://pequalnp.com/desk?gap={gid}",
        })
    print(f"[fetch_activity] fetched {len(records)} OpenGoat Desk gaps", file=sys.stderr)
    return records


def graphql_query(token, query, variables):
    headers = {"Authorization": f"Bearer {token}"}
    res = http_json(GITHUB_GRAPHQL_URL, payload={"query": query, "variables": variables}, headers=headers)
    if "errors" in res and res["errors"]:
        raise RuntimeError(f"GraphQL errors: {res['errors']}")
    return res["data"]


def fetch_discussions(token, max_items=DEFAULT_MAX_DISCUSSIONS):
    query = """
    query($owner: String!, $repo: String!, $cursor: String) {
      repository(owner: $owner, name: $repo) {
        discussions(first: 100, after: $cursor, orderBy: {field: UPDATED_AT, direction: DESC}) {
          pageInfo { hasNextPage endCursor }
          nodes {
            number
            title
            body
            url
            createdAt
            updatedAt
            upvoteCount
            answerChosenAt
            category { name }
            author { login }
            comments { totalCount }
          }
        }
      }
    }
    """
    records = []
    cursor = None
    while len(records) < max_items:
        data = graphql_query(token, query, {"owner": OWNER, "repo": REPO, "cursor": cursor})
        conn = data["repository"]["discussions"]
        nodes = conn.get("nodes") or []
        for d in nodes:
            if not d:
                continue
            num = int(d["number"])
            title = str(d.get("title") or "").strip()
            body = clean_text(d.get("body") or "", 900)
            cat = str((d.get("category") or {}).get("name") or "General").strip()
            author = str((d.get("author") or {}).get("login") or "ghost").strip()
            comments = int((d.get("comments") or {}).get("totalCount") or 0)
            upvotes = int(d.get("upvoteCount") or 0)
            answered = bool(d.get("answerChosenAt"))
            updated = str(d.get("updatedAt") or d.get("createdAt") or "")[:10]

            sig_parts = [cat, f"by @{author}"]
            if answered:
                sig_parts.append("Answered")
            if comments > 0:
                sig_parts.append(f"{comments} comments")
            if upvotes > 0:
                sig_parts.append(f"{upvotes} upvotes")
            if updated:
                sig_parts.append(f"updated {updated}")

            short_title = title if len(title) <= 130 else title[:129].rstrip() + "…"
            records.append({
                "name": f"Discussion #{num}",
                "short": f"#{num} {short_title}" if short_title else f"Discussion #{num}",
                "kind": "discussion",
                "area": "Discussions",
                "subarea": cat,
                "module": f"GitHub.Discussions.{cat}",
                "file": f"discussions/{num}",
                "line": num,
                "sig": " · ".join(sig_parts),
                "doc": body or title,
                "lab": "Discussions",
                "repo": f"{OWNER}/{REPO}",
                "url": str(d.get("url") or f"https://github.com/{OWNER}/{REPO}/discussions/{num}"),
            })
        pi = conn.get("pageInfo") or {}
        if not pi.get("hasNextPage") or not pi.get("endCursor"):
            break
        cursor = pi["endCursor"]
    print(f"[fetch_activity] fetched {len(records)} GitHub Discussions", file=sys.stderr)
    return records


def fetch_prs_by_states(token, states, max_items):
    query = """
    query($owner: String!, $repo: String!, $states: [PullRequestState!], $cursor: String) {
      repository(owner: $owner, name: $repo) {
        pullRequests(first: 100, states: $states, after: $cursor, orderBy: {field: UPDATED_AT, direction: DESC}) {
          pageInfo { hasNextPage endCursor }
          nodes {
            number
            title
            body
            state
            url
            createdAt
            updatedAt
            mergedAt
            author { login }
            comments { totalCount }
            labels(first: 5) { nodes { name } }
          }
        }
      }
    }
    """
    records = []
    cursor = None
    while len(records) < max_items:
        data = graphql_query(token, query, {
            "owner": OWNER,
            "repo": REPO,
            "states": states,
            "cursor": cursor,
        })
        conn = data["repository"]["pullRequests"]
        nodes = conn.get("nodes") or []
        for p in nodes:
            if not p:
                continue
            num = int(p["number"])
            title = str(p.get("title") or "").strip()
            body = clean_text(p.get("body") or "", 700)
            raw_state = str(p.get("state") or "OPEN").upper()
            state_label = {"OPEN": "Open", "MERGED": "Merged", "CLOSED": "Closed"}.get(raw_state, raw_state.title())
            author = str((p.get("author") or {}).get("login") or "ghost").strip()
            comments = int((p.get("comments") or {}).get("totalCount") or 0)
            labels = [str(l.get("name") or "") for l in ((p.get("labels") or {}).get("nodes") or []) if l and l.get("name")]
            ts = str(p.get("mergedAt") or p.get("updatedAt") or p.get("createdAt") or "")[:10]

            sig_parts = [state_label, f"by @{author}"]
            if ts:
                sig_parts.append(ts)
            if comments > 0:
                sig_parts.append(f"{comments} comments")
            if labels:
                sig_parts.append("labels: " + ", ".join(labels[:3]))

            short_title = title if len(title) <= 130 else title[:129].rstrip() + "…"
            records.append({
                "name": f"PR #{num}",
                "short": f"#{num} {short_title}" if short_title else f"PR #{num}",
                "kind": "pr",
                "area": "Pull Requests",
                "subarea": state_label,
                "module": f"GitHub.PullRequests.{state_label}",
                "file": f"pull/{num}",
                "line": num,
                "sig": " · ".join(sig_parts),
                "doc": body or title,
                "lab": "Pull Requests",
                "repo": f"{OWNER}/{REPO}",
                "url": str(p.get("url") or f"https://github.com/{OWNER}/{REPO}/pull/{num}"),
            })
            if len(records) >= max_items:
                break
        pi = conn.get("pageInfo") or {}
        if not pi.get("hasNextPage") or not pi.get("endCursor"):
            break
        cursor = pi["endCursor"]
    print(f"[fetch_activity] fetched {len(records)} GitHub PRs (states={states})", file=sys.stderr)
    return records


def main():
    if len(sys.argv) < 2:
        print(f"usage: {sys.argv[0]} <out_jsonl>", file=sys.stderr)
        sys.exit(2)

    out_path = sys.argv[1]
    max_open_prs = int(os.environ.get("MAX_OPEN_PRS", str(DEFAULT_MAX_OPEN_PRS)))
    max_closed_prs = int(os.environ.get("MAX_CLOSED_PRS", str(DEFAULT_MAX_CLOSED_PRS)))
    token = os.environ.get("GITHUB_TOKEN") or os.environ.get("GH_TOKEN") or ""

    all_records = []
    try:
        all_records.extend(fetch_desk_gaps())
    except Exception as e:
        print(f"[fetch_activity] warning: desk gaps fetch failed: {e}", file=sys.stderr)

    if token:
        all_records.extend(fetch_discussions(token))
        all_records.extend(fetch_prs_by_states(token, ["OPEN"], max_open_prs))
        all_records.extend(fetch_prs_by_states(token, ["MERGED", "CLOSED"], max_closed_prs))
    else:
        print("[fetch_activity] warning: GITHUB_TOKEN not set; skipping Discussions and PRs", file=sys.stderr)

    os.makedirs(os.path.dirname(os.path.abspath(out_path)), exist_ok=True)
    with open(out_path, "w", encoding="utf-8") as f:
        for rec in all_records:
            f.write(json.dumps(rec, ensure_ascii=False) + "\n")

    print(f"[fetch_activity] wrote {len(all_records)} total activity records to {out_path}", file=sys.stderr)


if __name__ == "__main__":
    main()
