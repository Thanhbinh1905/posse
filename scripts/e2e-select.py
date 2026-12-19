#!/usr/bin/env python3
"""Select the E2E tests a change touches, from a coverage map built on main.

map:    run every top-level E2E test in its own process with coverage on, and
        write which test executed which file:line blocks, and how long it took.
select: find the map of the nearest first-parent ancestor of the base, diff the
        change against that commit, pick the tests that execute changed code,
        print each test with its reasons and split them into shards.

docs/testing.md states the selection rules.
"""

import argparse
import concurrent.futures
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import time

MODULE = "github.com/thanhbinh1905/posse"
E2E_DIR = "internal/e2e"
TAGS = "e2e,perf"
MAP_FILE = "e2e-map.json"
ARTIFACT_PREFIX = "e2e-map-"
MAP_SEARCH_DEPTH = 50
SHARD_BUDGET_SECONDS = 150
MAX_SHARDS = 10
PARALLEL = 4
DEFAULT_SECONDS = 60.0
FULL_SUITE_FILES = ("go.mod", "go.sum")
FULL_SUITE_PREFIXES = (".github/actions/",)


def git(*args):
    return subprocess.run(["git", *args], check=True, capture_output=True, text=True).stdout


def log(message):
    print(message, file=sys.stderr)


class Line:
    __slots__ = ("code", "strings", "depth_before", "depth_after", "open_raw")


def scan_go(text):
    lines = []
    state = "code"
    depth = 0
    for raw in text.split("\n"):
        line = Line()
        line.depth_before = depth
        code, strings, current = [], [], []
        i, n = 0, len(raw)
        while i < n:
            c = raw[i]
            if state == "code":
                if raw.startswith("//", i):
                    break
                if raw.startswith("/*", i):
                    state, i = "block", i + 2
                    continue
                if c in "\"`'":
                    state = {"\"": "string", "`": "raw", "'": "rune"}[c]
                    current = []
                elif c in "{(":
                    depth += 1
                elif c in "})":
                    depth -= 1
                code.append(c)
            elif state == "block":
                if raw.startswith("*/", i):
                    state, i = "code", i + 2
                    continue
            elif state in ("string", "rune"):
                if c == "\\":
                    current.append(raw[i:i + 2])
                    i += 2
                    continue
                if c == ("\"" if state == "string" else "'"):
                    if state == "string":
                        strings.append("".join(current))
                    state = "code"
                    code.append(c)
                else:
                    current.append(c)
            elif state == "raw":
                if c == "`":
                    strings.append("".join(current))
                    state = "code"
                    code.append(c)
                else:
                    current.append(c)
            i += 1
        if state == "raw":
            current.append("\n")
        if state in ("string", "rune"):
            state = "code"
        line.code = "".join(code)
        line.strings = strings
        line.depth_after = depth
        line.open_raw = state == "raw"
        lines.append(line)
    return lines


DECL_RE = re.compile(r"^(func|type|var|const|import)\b")
FUNC_RE = re.compile(r"^func\s+(?:\([^)]*\)\s*)?([A-Za-z_]\w*)")
NAME_RE = re.compile(r"^\s*([A-Za-z_]\w*)")
IDENT_RE = re.compile(r"[A-Za-z_]\w*")


class Decl:
    __slots__ = ("kind", "names", "start", "end", "lines", "grouped")

    def text_code(self):
        return " ".join(line.code for line in self.lines)

    def strings(self):
        return [s for line in self.lines for s in line.strings]


def declarations(text):
    """Top-level declarations with 1-based inclusive line ranges."""
    lines = scan_go(text)
    decls, current = [], None
    for number, line in enumerate(lines, 1):
        if current is None:
            match = DECL_RE.match(line.code) if line.depth_before == 0 else None
            if not match:
                continue
            current = Decl()
            current.kind, current.start, current.lines, current.names = match.group(1), number, [], []
            current.grouped = False
            func = FUNC_RE.match(line.code)
            rest = line.code[len(current.kind):].strip()
            if func:
                current.names.append(func.group(1))
            elif rest.startswith("("):
                current.grouped = True
            else:
                name = NAME_RE.match(rest)
                if name:
                    current.names.append(name.group(1))
        else:
            if current.grouped and line.depth_before == 1:
                name = NAME_RE.match(line.code)
                if name:
                    current.names.append(name.group(1))
        current.lines.append(line)
        if line.depth_after == 0 and not line.open_raw:
            current.end = number
            decls.append(current)
            current = None
    return decls, lines


def decl_at(decls, line):
    for decl in decls:
        if decl.start <= line <= decl.end:
            return decl
    return None


class E2EPackage:
    def __init__(self, root):
        files = subprocess.run(
            ["go", "list", "-tags=" + TAGS, "-f", '{{join .TestGoFiles "\\n"}}', "./" + E2E_DIR],
            cwd=root, check=True, capture_output=True, text=True).stdout.split()
        self.decls = {}
        self.tests = {}
        self.parallel = set()
        by_name = {}
        for name in sorted(files):
            path = E2E_DIR + "/" + name
            with open(os.path.join(root, path), encoding="utf-8") as handle:
                decls, _ = declarations(handle.read())
            self.decls[path] = decls
            for decl in decls:
                for ident in decl.names:
                    by_name.setdefault(ident, []).append(decl)
                if decl.kind == "func" and decl.names and re.match(r"^Test[A-Z_0-9]", decl.names[0]) \
                        and "*testing.T" in decl.lines[0].code:
                    self.tests[decl.names[0]] = path
                    if any(line.depth_before == 1 and "t.Parallel()" in line.code for line in decl.lines):
                        self.parallel.add(decl.names[0])
        self.reaches = {}
        for test, path in self.tests.items():
            root_decl = next(d for d in self.decls[path] if d.kind == "func" and d.names[:1] == [test])
            seen, stack = set(), [root_decl]
            while stack:
                decl = stack.pop()
                if id(decl) in seen:
                    continue
                seen.add(id(decl))
                self.reaches.setdefault(id(decl), set()).add(test)
                for ident in set(IDENT_RE.findall(decl.text_code())):
                    stack.extend(by_name.get(ident, ()))

    def tests_reaching(self, decl):
        return self.reaches.get(id(decl), set())

    def tests_mentioning(self, literal):
        found = set()
        for decls in self.decls.values():
            for decl in decls:
                if literal in decl.strings():
                    found |= self.tests_reaching(decl)
        return found


def run_one(binary, test, covroot, logs):
    covdir = os.path.join(covroot, test)
    os.makedirs(covdir)
    env = dict(os.environ, GOCOVERDIR=covdir,
               GOFLAGS=(os.environ.get("GOFLAGS", "") + " -cover -coverpkg=" + MODULE + "/...").strip())
    started = time.monotonic()
    with open(os.path.join(logs, test + ".log"), "w", encoding="utf-8") as output:
        result = subprocess.run(
            [binary, "-test.run", "^" + test + "$", "-test.count=1", "-test.v", "-test.timeout=30m",
             "-test.gocoverdir=" + covdir],
            cwd=E2E_DIR, env=env, stdout=output, stderr=subprocess.STDOUT)
    seconds = time.monotonic() - started
    profile = os.path.join(covroot, test + ".txt")
    subprocess.run(["go", "tool", "covdata", "textfmt", "-i=" + covdir, "-o=" + profile], check=False)
    shutil.rmtree(covdir)
    blocks = set()
    if not os.path.exists(profile):
        return test, round(seconds, 1), result.returncode or 1, blocks
    with open(profile, encoding="utf-8") as handle:
        for row in handle:
            if row.startswith("mode:"):
                continue
            location, _, count = row.rstrip("\n").rpartition(" ")
            if count == "0":
                continue
            location = location.rpartition(" ")[0]
            path, _, span = location.rpartition(":")
            start, _, end = span.partition(",")
            blocks.add((path.removeprefix(MODULE + "/"), int(start.split(".")[0]), int(end.split(".")[0])))
    os.remove(profile)
    return test, round(seconds, 1), result.returncode, blocks


def build_map(args):
    os.chdir(git("rev-parse", "--show-toplevel").strip())
    work = tempfile.mkdtemp(prefix="e2e-map-")
    binary = os.path.join(work, "e2e.test")
    subprocess.run(["go", "test", "-c", "-tags=" + TAGS, "-cover", "-coverpkg=" + MODULE + "/...",
                    "-o", binary, "./" + E2E_DIR], check=True)
    listed = subprocess.run([binary, "-test.list", args.run], cwd=E2E_DIR, check=True,
                            capture_output=True, text=True).stdout.split()
    tests = sorted(name for name in listed if name.startswith("Test"))
    logs = args.logs or os.path.join(work, "logs")
    os.makedirs(logs, exist_ok=True)
    covroot = os.path.join(work, "cov")
    os.makedirs(covroot)
    index = {test: i for i, test in enumerate(tests)}
    seconds, files, failed = {}, {}, []
    with concurrent.futures.ThreadPoolExecutor(PARALLEL) as pool:
        futures = [pool.submit(run_one, binary, test, covroot, logs) for test in tests]
        for future in concurrent.futures.as_completed(futures):
            test, took, code, blocks = future.result()
            seconds[test] = took
            if code != 0:
                failed.append(test)
            log(f"{'FAIL' if code else 'ok  '} {test} {took}s {len(blocks)} blocks")
            for path, start, end in blocks:
                files.setdefault(path, {}).setdefault((start, end), []).append(index[test])
    shutil.rmtree(work, ignore_errors=True)
    data = {
        "commit": git("rev-parse", "HEAD").strip(),
        "tests": tests,
        "seconds": [seconds[test] for test in tests],
        "files": {path: [[start, end, sorted(ids)] for (start, end), ids in sorted(blocks.items())]
                  for path, blocks in sorted(files.items())},
    }
    with open(args.out, "w", encoding="utf-8") as handle:
        json.dump(data, handle, separators=(",", ":"))
    log(f"wrote {args.out}: {len(tests)} tests, {len(files)} files, {len(failed)} failed under coverage")
    for test in sorted(failed):
        log(f"failed under coverage (its blocks are still recorded): {test}")


def fetch_map(base, directory):
    """Download the map of the nearest first-parent ancestor of base."""
    for commit in git("rev-list", "--first-parent", f"--max-count={MAP_SEARCH_DEPTH}", base).split():
        name = ARTIFACT_PREFIX + commit
        try:
            run = subprocess.run(
                ["gh", "api", f"repos/{{owner}}/{{repo}}/actions/artifacts?name={name}&per_page=1",
                 "--jq", ".artifacts[] | select(.expired | not) | .workflow_run.id"],
                check=True, capture_output=True, text=True, timeout=60).stdout.strip()
            if not run:
                continue
            target = os.path.join(directory, commit)
            subprocess.run(["gh", "run", "download", run, "-n", name, "-D", target],
                           check=True, capture_output=True, text=True, timeout=300)
            with open(os.path.join(target, MAP_FILE), encoding="utf-8") as handle:
                return json.load(handle)
        except (OSError, subprocess.SubprocessError, ValueError) as error:
            log(f"could not fetch the coverage map of {commit}: {error}")
            return None
    return None


def changed_hunks(commit):
    """(path, status, [(old_start, old_count, new_start, new_count, removed, added)]) since commit,
    including uncommitted and untracked files."""
    files, current = [], None
    diff = git("diff", "--no-renames", "--no-ext-diff", "-U0", commit)
    for row in diff.split("\n"):
        if row.startswith("diff --git "):
            current = None
        elif row.startswith("--- "):
            old = row[4:]
        elif row.startswith("+++ "):
            new = row[4:]
            path = (new if new != "/dev/null" else old)[2:]
            status = "added" if old == "/dev/null" else "deleted" if new == "/dev/null" else "modified"
            current = (path, status, [])
            files.append(current)
        elif row.startswith("@@") and current is not None:
            match = re.match(r"@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@", row)
            o, oc, n, nc = (int(match.group(i)) if match.group(i) is not None else 1 for i in range(1, 5))
            current[2].append([o, oc, n, nc, [], []])
        elif current is not None and current[2] and row[:1] in ("-", "+"):
            current[2][-1][4 if row[0] == "-" else 5].append(row[1:])
    for path in git("ls-files", "--others", "--exclude-standard").split("\n"):
        if path:
            files.append((path, "added", []))
    return files


def is_comment_or_blank(text):
    stripped = text.strip()
    return not stripped or stripped.startswith("//")


def package_dir(root, path):
    """The nearest directory, upward, holding non-test Go files; "" for none."""
    directory = os.path.dirname(path)
    while directory:
        full = os.path.join(root, directory)
        if os.path.isdir(full) and any(
                name.endswith(".go") and not name.endswith("_test.go") for name in os.listdir(full)):
            return directory
        directory = os.path.dirname(directory)
    return ""


class Selection:
    def __init__(self, tests):
        self.known = set(tests)
        self.reasons = {}

    def add(self, tests, reason):
        for test in tests:
            if test in self.known:
                self.reasons.setdefault(test, [])
                if reason not in self.reasons[test]:
                    self.reasons[test].append(reason)


def select(root, data, package):
    names = data["tests"]
    by_file = {path: [(s, e, [names[i] for i in ids]) for s, e, ids in blocks]
               for path, blocks in data["files"].items()}

    def covering_package(directory):
        found = set()
        for path, blocks in by_file.items():
            if os.path.dirname(path) == directory:
                for _, _, tests in blocks:
                    found.update(tests)
        return found

    selection = Selection(package.tests)
    commit = data["commit"]
    for path, status, hunks in changed_hunks(commit):
        if path in FULL_SUITE_FILES or path.startswith(FULL_SUITE_PREFIXES):
            selection.add(package.tests, f"{path} changed: the E2E toolchain changed")
            continue
        if path.startswith(E2E_DIR + "/") and path.endswith("_test.go"):
            if status == "deleted" or path not in package.decls:
                continue
            decls = package.decls[path]
            if status == "added":
                for decl in decls:
                    selection.add(package.tests_reaching(decl), f"{path} added")
                continue
            for o, oc, n, nc, removed, added in hunks:
                if all(map(is_comment_or_blank, removed + added)):
                    continue
                for line in range(n, n + max(nc, 1)):
                    decl = decl_at(decls, line)
                    if decl is not None:
                        label = decl.names[0] if decl.names else decl.kind
                        selection.add(package.tests_reaching(decl), f"{path}:{line} changes {label}")
            continue
        if path.endswith(".go"):
            if path.endswith("_test.go"):
                continue
            blocks = by_file.get(path, [])
            if status == "deleted":
                for _, _, tests in blocks:
                    selection.add(tests, f"{path} deleted")
                continue
            if status == "added":
                directory = os.path.dirname(path)
                selection.add(covering_package(directory), f"{path} added: tests covering {directory}")
                continue
            old_decls, _ = declarations(git("show", f"{commit}:{path}"))
            for o, oc, n, nc, removed, added in hunks:
                if all(map(is_comment_or_blank, removed + added)):
                    continue
                first, last = (o, o + oc - 1) if oc else (o, o + 1)
                hit = [tests for s, e, tests in blocks if s <= last and e >= first]
                span = f"{first}" if first == last else f"{first}-{last}"
                for tests in hit:
                    selection.add(tests, f"{path}:{span} executed")
                if hit:
                    continue
                for line in range(first, last + 1):
                    decl = decl_at(old_decls, line)
                    if decl is None or decl.kind == "import":
                        continue
                    if decl.kind == "func":
                        for s, e, tests in blocks:
                            if s <= decl.end and e >= decl.start:
                                selection.add(tests, f"{path}:{line} in {decl.names[0]}, which runs")
                    else:
                        directory = os.path.dirname(path)
                        label = decl.names[0] if decl.names else decl.kind
                        selection.add(covering_package(directory),
                                      f"{path}:{line} changes {decl.kind} {label}: tests covering {directory}")
            continue
        if "/testdata/" in path and not path.startswith(E2E_DIR + "/"):
            continue
        if path.startswith(E2E_DIR + "/") or not package_dir(root, path):
            if path.endswith(".md"):
                continue
            literal = os.path.basename(path)
            selection.add(package.tests_mentioning(literal), f"{path} changed: test reads {literal}")
            continue
        directory = package_dir(root, path)
        selection.add(covering_package(directory), f"{path} changed: tests covering {directory}")
    return selection


def shard(tests, seconds, parallel):
    """Longest-first assignment to the fewest shards whose estimated wall time,
    serial seconds plus parallel seconds over PARALLEL, fits the budget."""
    order = sorted(tests, key=lambda test: (-seconds.get(test, DEFAULT_SECONDS), test))

    def estimate(load):
        return load[0] + load[1] / PARALLEL

    for count in range(1, MAX_SHARDS + 1):
        loads = [[0.0, 0.0, []] for _ in range(count)]
        for test in order:
            target = min(range(count), key=lambda i: (estimate(loads[i]), i))
            loads[target][1 if test in parallel else 0] += seconds.get(test, DEFAULT_SECONDS)
            loads[target][2].append(test)
        if max(estimate(load) for load in loads) <= SHARD_BUDGET_SECONDS or count == MAX_SHARDS:
            return [(estimate(load), sorted(load[2])) for load in loads if load[2]]
    return []


def run_select(args):
    root = git("rev-parse", "--show-toplevel").strip()
    os.chdir(root)
    package = E2EPackage(root)
    data = None
    if args.map:
        with open(args.map, encoding="utf-8") as handle:
            data = json.load(handle)
    else:
        with tempfile.TemporaryDirectory(prefix="e2e-map-") as directory:
            data = fetch_map(args.base, directory)
    if data is None:
        selection = Selection(package.tests)
        selection.add(package.tests, f"no coverage map in the last {MAP_SEARCH_DEPTH} first-parent commits of main")
        seconds = {}
        source = "no coverage map: full suite"
    else:
        selection = select(root, data, package)
        seconds = dict(zip(data["tests"], data["seconds"]))
        source = f"coverage map of {data['commit'][:12]}, diff {data['commit'][:12]}..working tree"
    chosen = sorted(selection.reasons)
    shards = shard(chosen, seconds, package.parallel)
    report = [f"selected {len(chosen)} of {len(package.tests)} E2E tests ({source}), {len(shards)} shard(s)"]
    for test in chosen:
        reasons = selection.reasons[test]
        more = f"; and {len(reasons) - 3} more" if len(reasons) > 3 else ""
        report.append(f"  {test}: {'; '.join(reasons[:3])}{more}")
    for number, (estimate, tests) in enumerate(shards, 1):
        report.append(f"  shard {number}: {len(tests)} tests, about {round(estimate)}s")
    print("\n".join(report))
    if args.github_output:
        matrix = [{"shard": number, "run": "^(" + "|".join(tests) + ")$"}
                  for number, (_, tests) in enumerate(shards, 1)]
        with open(args.github_output, "a", encoding="utf-8") as handle:
            handle.write(f"count={len(chosen)}\nshards={json.dumps(matrix, separators=(',', ':'))}\n")
    if args.summary:
        with open(args.summary, "a", encoding="utf-8") as handle:
            handle.write("## E2E selection\n\n```\n" + "\n".join(report) + "\n```\n")
    if args.run_pattern:
        with open(args.run_pattern, "w", encoding="utf-8") as handle:
            handle.write("^(" + "|".join(chosen) + ")$\n" if chosen else "")


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    commands = parser.add_subparsers(dest="command", required=True)
    build = commands.add_parser("map", help="build the coverage map of the current commit")
    build.add_argument("--out", default=MAP_FILE)
    build.add_argument("--logs", help="directory for per-test logs")
    build.add_argument("--run", default=".", help="only tests matching this regexp")
    choose = commands.add_parser("select", help="select the E2E tests the change touches")
    choose.add_argument("--base", default="origin/main", help="commit whose first-parent history holds the map")
    choose.add_argument("--map", help="use this map file instead of downloading one")
    choose.add_argument("--github-output", help="append count= and shards= for GitHub Actions")
    choose.add_argument("--summary", help="append the report as Markdown")
    choose.add_argument("--run-pattern", help="write a go test -run pattern of every selected test")
    args = parser.parse_args()
    if args.command == "map":
        build_map(args)
    else:
        run_select(args)


if __name__ == "__main__":
    main()
