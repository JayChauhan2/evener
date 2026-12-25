"""End a traced lane: print what each program touched in the repository and exit
as the lane's command did. argv is OUTDIR. Only names of repository and git
files and of programs, nothing from the environment."""
import base64, collections, json, os, re, subprocess, sys, zlib

out = sys.argv[1]
note = lambda level, title, text: print(f"::{level} title={title}::" + text.replace("%", "%25").replace("\r", "%0D").replace("\n", "%0A"))
text = open(os.path.join(out, "engine.err"), errors="replace").read()
try:
    lines = open(os.path.join(out, "observations.jsonl")).read().splitlines()
except FileNotFoundError:
    lines = []
if len(lines) != 1:
    note("error", "lane", f"{len(lines)} observations\n" + text[-1500:])
    sys.exit(1)
o = json.loads(lines[0])
repo = {f: how for f, how in (o.get("repo") or {}).items() if how.split(" ")[0] != "w"}
git = {f: how for f, how in (o.get("git") or {}).items() if not re.search(r"objects/", f)}
kept = {"lane": o["lane"], "failure": o.get("failure", ""), "seconds": o["seconds"], "repo": repo, "git": git,
        "unplaced": o.get("unplaced") or [], "left": o.get("left") or [],
        "commit": subprocess.run(["git", "rev-parse", "HEAD"], capture_output=True, text=True, check=True).stdout.strip()}
data = base64.b64encode(zlib.compress(json.dumps(kept).encode(), 9)).decode()
size = 4000
parts = [data[i:i + size] for i in range(0, len(data), size)]
for i, part in enumerate(parts):
    print(f"OBS {i + 1}/{len(parts)} {part}")
programs = collections.Counter()
for how in repo.values():
    for p in how.partition(" ")[2].split(", "):
        programs[p.partition(":")[0]] += 1
failed = "\n".join(sorted(set(re.findall(r"(?m)^ *--- FAIL.*|^FAIL.*|^.*TestMain: .*|^panic: .*|^make: .*", text)))[:25])
summary = (f"{o['lane']}: {o.get('failure') or 'exited with 0'} after {o['seconds']:.0f}s, {len(repo)} repository paths\n"
           + "\n".join(f"{n} {p}" for p, n in programs.most_common(40)) + ("\n" + failed if failed else ""))
note("error" if o.get("failure") else "notice", "lane", summary[:3900])
sys.exit(1 if o.get("failure") else 0)
