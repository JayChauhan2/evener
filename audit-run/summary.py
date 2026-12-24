"""Report a cell as check annotations, 3.8 KB each: argv is OUTDIR FIRST COUNT."""
import collections, json, os, re, sys

out, first, count = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])

def read(name):
    try:
        with open(os.path.join(out, name), errors="replace") as f:
            return f.read()
    except FileNotFoundError:
        return ""

tracked = set(os.popen("git ls-files").read().split("\n"))
runs = []
for line in read("observations.jsonl").splitlines():
    try:
        runs.append(json.loads(line))
    except ValueError:
        pass
name = lambda o: (o.get("lane") or o.get("package", "")) + (" " + o["test"] if o.get("test") else "")
sections = []

def section(title, lines):
    lines = list(lines)
    if lines:
        sections.append((title, lines))

files = collections.Counter()
kinds = lambda how: how.split()[0]
section("totals", [
    read("status").strip(),
    f"observations {len(runs)}, packages {len({o.get('package') for o in runs if o.get('package')})}, tests ran {sum(o['ran'] for o in runs)}, "
    f"skipped {sum(len(o.get('skipped') or []) for o in runs)}, failed {sum(len(o.get('failed') or []) for o in runs)}, "
    f"not clean {sum(1 for o in runs if o.get('failure'))}",
    f"seconds {sum(o['seconds'] for o in runs):.0f}, cpu {sum(o['cpu_seconds'] for o in runs):.0f}, unplaced {sum(len(o.get('unplaced') or []) for o in runs)}",
    "changed tracked files: " + (read("changed-files").strip() or "none"),
])

def kind(f):
    base = f.rsplit("/", 1)[-1]
    if base.startswith("input_audit_new_entry"):
        return "NEW" + base[len("input_audit_new_entry"):]
    return "*_test.go" if base.endswith("_test.go") else "*" + os.path.splitext(base)[1] if "." in base[1:] else base

def findings(text):
    """One line for each way a file was touched: the files by directory and kind, then who touched them."""
    groups = collections.defaultdict(lambda: (set(), set()))
    for f, who, how, lanes in re.findall(r"UNDECLARED (.*)\n  touched by (.*) \((.*?)\)\n  a change to it skips (.*)", text):
        files_, whos = groups[(how, lanes)]
        files_.add(f)
        whos.add(who)
    lines = []
    for (how, lanes), (files_, whos) in sorted(groups.items(), key=lambda g: -len(g[1][0])):
        if len(files_) <= 12:
            names = " ".join(sorted(files_))
        else:
            by = collections.defaultdict(list)
            for f in sorted(files_):
                by["/".join(f.split("/")[:-1][:2]) + "/**/" + kind(f)].append(f)
            names = " ".join(f"{d}({len(fs)})" if len(fs) > 1 else fs[0] for d, fs in sorted(by.items(), key=lambda x: -len(x[1]))[:40])
        lines.append(f"[{how}] {len(files_)} files | skips {lanes} | {names} | {len(whos)} touching: {', '.join(sorted(whos)[:12])}")
    return lines

for rules in ("engine", "main"):
    text = read(rules + ".out")
    section(f"MISSES under {rules} rules", findings(text) or ["none; last line: " + (text.strip().splitlines() or ["-"])[-1]])

package = collections.defaultdict(collections.Counter)
example = collections.defaultdict(list)
for line in read("package-level.tsv").splitlines():
    parts = line.split("\t")
    if len(parts) < 5 or parts[0] != "PKGMISS":
        continue
    who = (parts[1] + " " + parts[2]).strip()
    package[who][(parts[4].split(" ")[1:] or ["?"])[0] + ":" + kinds(parts[4])] += 1
    if len(example[who]) < 4:
        example[who].append(parts[3])
section("tests touching files not tied to their package (whole-tree rule off)",
        [f"{who}: {sum(c.values())} {dict(c.most_common(5))} e.g. {', '.join(example[who])}" for who, c in sorted(package.items(), key=lambda x: -sum(x[1].values()))])
section("failed", [f"{name(o)}: {o.get('failure')} {' '.join((o.get('failed') or [])[:3])} :: " +
                   " / ".join([l.strip() for l in (o.get("output") or "").splitlines() if l.strip()][:6])[:400] for o in runs if o.get("failure")])
if read("engine.err"):
    section("stderr tail", read("engine.err").splitlines()[-25:])
section("skipped", [" ".join(sorted({(o.get("package") or "") + ":" + t for o in runs for t in o.get("skipped") or []}))])
for o in runs:
    for f, how in (o.get("repo") or {}).items():
        if f in tracked:
            files[name(o)] += 1
if any(o.get("package") == "." for o in runs):
    section("root tests: tracked files touched", [
        f"{o['test']} {o['seconds']:.1f}s {files[name(o)]}: " + (" ".join(sorted(f for f in o.get("repo") or {} if f in tracked)[:12]) if files[name(o)] <= 12 else "")
        for o in runs])
else:
    section("widest runs: tracked files touched", [f"{k} {v}" for k, v in files.most_common(60)])
if runs and runs[0].get("lane"):
    tops = collections.Counter()
    for f, how in (runs[0].get("repo") or {}).items():
        if f in tracked:
            tops[("/".join(f.split("/")[:2]), kinds(how))] += 1
    section("lane: tracked files by directory", [f"{d} {k} {n}" for (d, k), n in tops.most_common(80)])
peers = collections.Counter(re.sub(r"\d{4,}", "N", p) if p.startswith("unix") else p for o in runs for p in o.get("network") or [])
section("network peers", [f"{p} {n}" for p, n in peers.most_common(60)])
quiet = re.compile(r"^/(proc|sys|usr/lib/locale|usr/share/(locale|zoneinfo)|etc/(ld\.so|localtime|locale)|lib/|usr/lib/(x86_64|gcc|python3)|lib64|dev($|/)|usr/include|opt/hostedtoolcache|usr/lib/node_modules)")
outside = collections.Counter(re.sub(r"\d{3,}", "N", p) for o in runs for p, how in (o.get("outside") or {}).items() if not quiet.match(p) and "w" not in kinds(how) and kinds(how) != "a")
section("outside the repository, read or asked about", [f"{p} {n}" for p, n in outside.most_common(150)])
programs = collections.Counter(re.sub(r"\d{3,}", "N", p) for o in runs for p in o.get("programs") or [])
section("programs", [" ".join(f"{p}({n})" for p, n in programs.most_common(150))])
section("environment", [f"{len({e for o in runs for e in o.get('env') or []})} variables looked up, names in the artifact only"])
git = collections.Counter(re.sub(r"[0-9a-f]{2}/[0-9a-f]{38}", "OBJECT", k) + ":" + kinds(how) for o in runs for k, how in (o.get("git") or {}).items())
section("git state", [" ".join(f"{k}({n})" for k, n in git.most_common(60))])
slow = sorted(runs, key=lambda o: -o["seconds"])[:15]
section("slowest", [f"{name(o)} {o['seconds']:.1f}s cpu {o['cpu_seconds']:.1f}" for o in slow])

chunks = []
for title, lines in sections:
    text = ""
    for line in lines:
        line = line[:3600]
        if len(text) + len(line) > 3700:
            chunks.append((title, text))
            text = ""
        text += line + "\n"
    chunks.append((title, text))
print(f"{len(chunks)} chunks; annotations carry the first 45")
for i, (title, text) in enumerate(chunks[first:first + count]):
    level = ("notice", "warning", "error")[i // 10]
    escape = lambda s: s.replace("%", "%25").replace("\r", "%0D").replace("\n", "%0A")
    print(f"::{level} title={first + i:02d}/{len(chunks)} {escape(title).replace(',', '%2C').replace(':', '%3A')}::{escape(text)}")
