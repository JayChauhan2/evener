"""Print each run's repository files, one run a line: argv is OUTDIR. Only names of
tests and of files in the repository, nothing from the environment."""
import collections, json, os, sys

tracked = set(os.popen("git ls-files").read().split("\n"))
dirs = {d for f in tracked for d in [f.rsplit("/", 1)[0]] if "/" in f}
try:
    lines = open(os.path.join(sys.argv[1], "observations.jsonl"), errors="replace")
except FileNotFoundError:
    sys.exit(0)
for line in lines:
    try:
        o = json.loads(line)
    except ValueError:
        continue
    touched = [(f, how) for f, how in (o.get("repo") or {}).items() if f in tracked or (how.split()[0] != "s" and (f in dirs or "a" in how.split()[0]))]
    files = sum(1 for f, _ in touched if f in tracked)
    if len(touched) > 400:
        by = collections.Counter((f.split("/")[0], how) for f, how in touched)
        text = " ".join(f"{d}/*:{h.replace(' ', ':')}({n})" for (d, h), n in by.most_common(40))
    else:
        text = " ".join(f"{f}:{how.replace(' ', ':')}" for f, how in touched)
    print("\t".join(["TOUCHED", o.get("lane") or o.get("package", ""), o.get("test", ""), f"{o['seconds']:.2f}", f"{o['cpu_seconds']:.2f}",
                     "failed" if o.get("failure") else "ran" if o["ran"] else "skipped" if o.get("skipped") else "-", str(files), text]))
