"""Weekly cost and rework report from the Posse database and Git. Writes nothing.

  python3 -I scripts/metrics.py [--cases] [posse.db]

Cost is recorded tokens at API list prices, not a bill. A Task counts when it
closes, in the week Posse recorded it.

Rework is the share of the lines a Task merged that a later `fix` commit on the
same branch changed or deleted within 7 days. --cases lists each one. Git is
read as it is on disk: nothing is fetched. A pull request merged by rebase
counts only its last commit.
"""
import argparse, collections, datetime, functools, json, os, pathlib, re, sqlite3, subprocess

# USD per million tokens: input, cache read, cache write, output. Read on 2026-12-25 from
# https://platform.claude.com/docs/en/about-claude/pricing (cache write is the 1-hour price) and
# https://developers.openai.com/api/docs/pricing
PRICES = {
    "claude-opus-5-6": (4, 0.20, 8, 20),
    "claude-sonnet-5-6": (2, 0.10, 4, 10),
    "claude-haiku-5-5": (0.10, 0.01, 0.20, 0.50),
    "gpt-6.3-astra": (8, 0.40, 8, 40),
    "gpt-6.1-sol": (2, 0.10, 2, 10),
    "gpt-6-luna": (0.10, 0.01, 0.10, 0.50),
    "gpt-5.6-luna": (0.20, 0.02, 0.20, 1.20),
}
# A higher price starts above this many prompt tokens in one request. Records hold
# totals, so the average request picks the price.
LONG = {
    "claude-haiku-5-5": (100_000, (0.50, 0.05, 1, 2.50)),
    "gpt-6.3-astra": (272_000, (16, 0.80, 16, 60)),
    "gpt-6.1-sol": (272_000, (4, 0.20, 4, 15)),
    "gpt-6-luna": (272_000, (0.20, 0.02, 0.20, 0.75)),
    "gpt-5.6-luna": (272_000, (0.40, 0.04, 0.40, 1.80)),
}
ROLES = ("Lead", "Worker", "Greenhouse")
WEEKS = 4
WINDOW = 7 * 86400
LOCKFILES = re.compile(r"(^|/)(go\.sum|package-lock\.json|pnpm-lock\.yaml|[^/]*\.lock)$")


def week(seconds):
    day = datetime.date.fromtimestamp(seconds)
    return day - datetime.timedelta(days=day.weekday())


def costs(db):
    """Sum USD and tokens by (week, role, model, project)."""
    usd = collections.Counter()
    worker = collections.defaultdict(lambda: [0, 0, 0, 0])
    unpriced = collections.Counter()
    for project, task, kind, data, at in db.execute(
            "select p.name, e.task_id, e.kind, e.data_json, e.received_at from events e"
            " join projects p on p.id = e.project_id where e.kind in ('usage', 'greenhouse_usage')"):
        row = json.loads(data)
        role = "Greenhouse" if kind == "greenhouse_usage" else "Worker" if task else "Lead"
        model = row.get("model", "unknown").split("/")[-1]
        if kind == "usage":
            tokens = [row.get(k, 0) for k in ("input", "cache_read", "cache_write", "output")]
            requests = row.get("requests", 0)
        else:
            t = row.get("tokens") or {}
            tokens = [t.get(k, 0) for k in ("input_tokens", "cached_input_tokens", "cache_write_tokens", "output_tokens")]
            requests = t.get("model_calls", 0)
        when = week(at / 1000)
        if role == "Worker":
            worker[when] = [a + b for a, b in zip(worker[when], tokens)]
        if row.get("incomplete") or model not in PRICES and any(tokens):
            unpriced[when] += 1
        if model not in PRICES:
            continue
        price = PRICES[model]
        if model in LONG and sum(tokens[:3]) > LONG[model][0] * max(requests, 1):
            price = LONG[model][1]
        usd[when, role, model, project] += sum(n * p for n, p in zip(tokens, price)) / 1e6
    return usd, worker, unpriced


def git(root, *args):
    return subprocess.run(["git", "--no-optional-locks", "-c", "core.quotePath=false", "-C", root, *args],
                          capture_output=True, text=True, errors="replace", check=True).stdout


def quiet_git(root, *args):
    try:
        return git(root, *args).strip()
    except (subprocess.CalledProcessError, OSError):
        return ""


def merged_commits(db):
    """Group what Tasks merged by repository and branch, reading each repository from its newest clone."""
    rows = db.execute(
        "select p.name, p.root, m.name, m.path, coalesce(nullif(tm.target_branch, ''), m.default_branch), tm.landed_ref,"
        " tm.landed_ref = tm.gated_sha"
        " from task_members tm join tasks t on t.id = tm.task_id join projects p on p.id = t.project_id"
        " join members m on m.project_id = p.id and m.name = tm.repo"
        " where tm.state = 'merged' and tm.landed_ref != ''").fetchall()
    groups, remotes, gone = collections.defaultdict(list), collections.defaultdict(set), []
    for project, root, member, path, branch, sha, forwarded in rows:
        clone = os.path.normpath(os.path.join(root, path))
        if not os.path.isdir(clone):
            gone.append((member, branch, (project, clone, sha, forwarded)))
            continue
        remote = (quiet_git(clone, "remote", "get-url", "origin") or clone).removesuffix(".git")
        remotes[member].add(remote)
        groups[remote, branch].append((project, clone, sha, forwarded))
    # A repository registered again elsewhere still holds what the removed clone merged.
    for member, branch, merge in gone:
        found = remotes.get(member, ())
        groups[next(iter(found)) if len(found) == 1 else merge[1], branch].append(merge)
    return groups


def tip(clone, branch):
    for ref in (f"refs/remotes/origin/{branch}", f"refs/heads/{branch}"):
        found = quiet_git(clone, "log", "-1", "--format=%ct %H", ref, "--")
        if found:
            return int(found.split()[0]), found.split()[1], clone
    return None


def before_forward(clone, branch, sha):
    """Return the target tip a fast-forward to sha replaced, from the reflog of the clone that merged it."""
    for tip_then in quiet_git(clone, "log", "--walk-reflogs", "--format=%H", f"refs/heads/{branch}", "--").split():
        if quiet_git(clone, "merge-base", tip_then, sha) != sha:
            return tip_then
    return None


def removed_lines(root, commit):
    """Yield (path, ranges) for the lines of the first parent that the commit changed or deleted."""
    patch = git(root, "diff", "--no-ext-diff", "--no-textconv", "--src-prefix=a/", "--dst-prefix=b/",
                "-M", "-U0", "--ignore-submodules=all", f"{commit}^1", commit, "--")
    for part in re.split(r"^diff --git ", patch, flags=re.M)[1:]:
        old = re.search(r"^--- a/(.*?)\t?$", part, re.M)
        ranges = [(start, count or "1") for start, count in re.findall(r"^@@ -(\d+)(?:,(\d+))? ", part, re.M)
                  if count != "0"]
        if old and ranges and not LOCKFILES.search(old[1]):
            yield old[1], ranges


def rework(db):
    """Return added and reworked lines by (week, project), the cases, and the merges Git does not hold."""
    added, changed = collections.Counter(), collections.Counter()
    cases, missing = [], 0
    for (_, branch), merges in merged_commits(db).items():
        tips = [t for t in (tip(clone, branch) for clone in {m[1] for m in merges}) if t]
        if not tips:
            missing += len(merges)
            continue
        _, head, root = max(tips)
        history = set(git(root, "rev-list", "--first-parent", head).split())
        origin, landed = {}, {}
        for project, clone, sha, forwarded in merges:
            base = before_forward(clone, branch, sha) if forwarded else f"{sha}^1"
            if sha not in history or not base:
                missing += 1
                continue
            when = int(git(root, "show", "-s", "--format=%ct", sha))
            landed[sha] = project, when
            origin.update(dict.fromkeys(git(root, "rev-list", sha, f"^{base}").split(), sha))
            for line in git(root, "diff", "--numstat", "--no-ext-diff", "--no-textconv", "--ignore-submodules=all", base, sha).splitlines():
                plus, _, path = line.split("\t", 2)
                if plus != "-" and not LOCKFILES.search(path):
                    added[week(when), project] += int(plus)
        if not landed:
            continue
        since = min(when for _, when in landed.values())
        for line in git(root, "log", "--first-parent", "--min-parents=1", f"--since=@{since}", "--format=%H %ct", head).splitlines():
            fix, at = line.split()
            # A merge is a fix only when everything it brought in is one.
            subjects = git(root, "log", "--no-merges", "--format=%s", fix, f"^{fix}^1").splitlines()
            if not subjects or not all(re.match(r"fix\b", s, re.I) for s in subjects):
                continue
            for path, ranges in removed_lines(root, fix):
                spans = [arg for start, count in ranges for arg in ("-L", f"{start},+{count}")]
                blame = git(root, "blame", "--porcelain", *spans, f"{fix}^1", "--", path)
                hits = collections.defaultdict(list)
                for sha, number in re.findall(r"^([0-9a-f]{40}) \d+ (\d+)", blame, re.M):
                    merge = origin.get(sha)
                    if merge and merge != origin.get(fix) and int(at) - landed[merge][1] <= WINDOW:
                        hits[merge].append(int(number))
                for merge, numbers in hits.items():
                    project, when = landed[merge]
                    changed[week(when), project] += len(numbers)
                    cases.append((when, project, root, merge, fix, path, numbers))
    return added, changed, cases, missing


@functools.cache
def subject(root, sha):
    return git(root, "show", "-s", "--format=%s", sha).strip()


def spans(numbers):
    out = []
    for n in sorted(numbers):
        if out and n == out[-1][1] + 1:
            out[-1][1] = n
        else:
            out.append([n, n])
    return ",".join(str(a) if a == b else f"{a}-{b}" for a, b in out)


def table(weeks, sections):
    width = max(len(label) for _, rows in sections for label, _ in rows) + 2
    today = datetime.date.today()
    print(" " * width + "".join(f"{str(w) + ('*' if today < w + datetime.timedelta(14) else ' '):>14}" for w in weeks))
    for title, rows in sections:
        print(title)
        for label, cells in rows:
            print(f"  {label:<{width - 2}}" + "".join(f"{cells.get(w, '-'):>13} " for w in weeks))


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    home = os.environ.get("POSSE_HOME") or os.path.expanduser("~/.posse")
    parser.add_argument("db", nargs="?", default=os.path.join(home, "posse.db"))
    parser.add_argument("--cases", action="store_true", help="list every reworked line range")
    args = parser.parse_args()
    db = sqlite3.connect(pathlib.Path(args.db).resolve().as_uri() + "?mode=ro", uri=True)
    db.execute("begin")
    usd, worker, unpriced = costs(db)
    added, changed, cases, missing = rework(db)
    weeks = sorted({k[0] for k in usd} | set(worker) | {k[0] for k in added})[-WEEKS:]
    if not weeks:
        print("No usage records and no merged Tasks yet.")
        return

    def money(position, names):
        rows = []
        for name in names:
            total = collections.Counter()
            for key, value in usd.items():
                if key[position] == name:
                    total[key[0]] += value
            if any(w in total for w in weeks):
                rows.append((name, {w: f"{total[w]:.2f}" for w in total}, sum(total[w] for w in weeks)))
        if position != 1:
            rows.sort(key=lambda r: -r[2])
        return [r[:2] for r in rows]

    whole = collections.Counter()
    for key, value in usd.items():
        whole[key[0]] += value
    share = []
    for project in sorted({p for _, p in added}) + [None]:
        cells = {}
        for w in weeks:
            keys = [k for k in added if k[0] == w and project in (None, k[1])]
            lines = sum(added[k] for k in keys)
            if lines:
                cells[w] = f"{sum(changed[k] for k in keys) / lines:.1%}"
        if cells:
            share.append((project or "All", cells))
    lines = []
    for label, counts in (("Added", added), ("Reworked", changed)):
        lines.append((label, {w: f"{sum(v for k, v in counts.items() if k[0] == w):,}"
                              for w in weeks if any(k[0] == w for k in added)}))
    kinds = ("Input", "Cache read", "Cache write", "Output")

    print("Posse weekly report. Weeks start on Monday. * = the week or its 7-day rework window is still open.\n")
    table(weeks, [
        ("Cost by role, USD", money(1, ROLES) + [("Total", {w: f"{v:.2f}" for w, v in whole.items()})]),
        ("Cost by model, USD", money(2, sorted({k[2] for k in usd}))),
        ("Cost by Project, USD", money(3, sorted({k[3] for k in usd}))),
        ("Worker tokens", [(kind, {w: f"{t[i]:,}" for w, t in worker.items()}) for i, kind in enumerate(kinds)]),
        ("Usage records with missing or unpriced tokens", [("Records", {w: str(n) for w, n in unpriced.items()})]),
        ("Rework: merged lines a fix changed within 7 days", share),
        ("Lines, all Projects", lines),
    ])
    if missing:
        print(f"\n{missing} merged commits are left out of rework: the local clone does not show what they added.")
    if args.cases:
        print("\nRework cases: merged commit -> fix commit, file and line numbers before the fix")
        last = None
        for when, project, root, merge, fix, path, numbers in sorted(cases, key=lambda c: (-c[0], c[3], c[4], c[5])):
            if week(when) not in weeks:
                continue
            if last != (merge, fix):
                last = merge, fix
                print(f"\n{project}  {merge[:10]} {subject(root, merge)}\n  -> {fix[:10]} {subject(root, fix)}")
            print(f"     {path}:{spans(numbers)} ({len(numbers)})")


if __name__ == "__main__":
    main()
