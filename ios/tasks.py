"""Print the long nodes of a build log: start, length, depth, name."""
import json, sys
log = json.load(sys.stdin); rows = []
def walk(n, depth=0):
    if n.get("startTime"): rows.append((n["startTime"], n.get("duration") or 0, depth, n.get("title", "")))
    for k in n.get("subsections") or []: walk(k, depth + 1)
walk(log)
t0 = min(r[0] for r in rows)
for s, d, depth, t in sorted(rows):
    if d >= 6: print("%5d +%4d %s%s" % (s - t0, d, "  " * depth, t.replace("\n", " ")[:120]))
