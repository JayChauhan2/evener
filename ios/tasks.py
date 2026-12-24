"""Print the long tasks of a build log: start, length, name."""
import json, sys
log = json.load(sys.stdin); rows = []; total = {}
def walk(n, depth=0):
    start, length = n.get("startTime"), n.get("duration") or 0
    kids = n.get("subsections") or []
    if start and not kids: rows.append((start, length, n.get("title", "")))
    for k in kids: walk(k, depth + 1)
walk(log)
t0 = min(r[0] for r in rows)
for s, d, t in sorted(rows):
    kind = t.split(" ")[0]; total[kind] = total.get(kind, 0) + d
    if d >= 5: print("%5d +%4d  %s" % (s - t0, d, t[:130]))
print("end", int(max(r[0] + r[1] for r in rows) - t0))
print("by kind", sorted(((int(v), k) for k, v in total.items()), reverse=True)[:12])
