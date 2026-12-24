"""Run the tests that skipped under the trace again without it: argv is OUTDIR. A test
that runs here and not there was stopped by the tracer, so nothing observed it."""
import collections, json, os, re, subprocess, sys

skipped = collections.defaultdict(set)
for line in open(os.path.join(sys.argv[1], "observations.jsonl"), errors="replace"):
    o = json.loads(line)
    for t in o.get("skipped") or []:
        skipped[o["package"]].add(t)
for pkg, tests in sorted(skipped.items()):
    tops = sorted({t.split("/")[0] for t in tests})
    # The gate runs the root module's tests in full and the others' short.
    root = subprocess.run(["go", "list", "-f", "{{.Module.Path}}", "."], cwd=pkg, capture_output=True, text=True).stdout.strip().endswith("/evener")
    out = subprocess.run(["go", "test", *([] if root else ["-short"]), "-count=1", "-v", "-run", "^(" + "|".join(tops) + ")$", "."], cwd=pkg, capture_output=True, text=True).stdout
    still = set(re.findall(r"^\s*--- SKIP: (\S+)", out, flags=re.M))
    for t in sorted(tests):
        print("\t".join(["SKIPPED", pkg, t, "also untraced" if t in still else "only traced"]))
