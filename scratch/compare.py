import os

root = "/tmp/out"


def load(box, side):
    rows = {}
    with open(f"{root}/{box}/{side}", encoding="utf-8", newline="\n") as f:
        for row in f.read().split("\n")[:-1]:
            line, _, offers = row.partition("\x01")
            rows[line] = sorted(o for o in offers.split("\x02") if o)
    return rows


words = lambda offers: {o.split("=")[0] for o in offers}
boxes = [b for b in sorted(os.listdir(root)) if os.path.exists(f"{root}/{b}/nofb")]
asked = [l for l in open("/tmp/w/lines", encoding="utf-8", newline="\n").read().split("\n") if l]
data = {b: {s: load(b, s) for s in ("main", "head", "onlyo", "nofb")} for b in boxes}
for b in boxes:
    version = open(f"{root}/{b}/version").read().strip()
    d = data[b]
    for s in d:
        missing = [l for l in asked if l not in d[s]]
        if missing:
            print("MISSING ANSWERS", b, s, len(missing), missing[:5])
    with_offers = sum(1 for l in asked if d["head"].get(l))
    print(f"\n#### {b} ({version}): {len(asked)} lines asked, {with_offers} with offers")
    for other in ("head", "onlyo", "nofb"):
        diff = [l for l in asked if d["main"].get(l) != d[other].get(l)]
        print(f"main against {other}: {len(diff)} lines differ")
        lost, gained, removed, desc = [], [], [], 0
        for l in diff:
            m, h = words(d["main"].get(l, [])), words(d[other].get(l, []))
            if h - m:
                gained.append((l, sorted(h - m), sorted(m - h)))
            if m - h:
                removed.append((l, sorted(m - h)))
            if m == h:
                desc += 1
        print(f"   words removed on {len(removed)} lines, words added on {len(gained)} lines, only a description on {desc}")
        kinds = {}
        for l, r in removed:
            kinds.setdefault(tuple(r), []).append(l)
        for r, ls in sorted(kinds.items(), key=lambda k: -len(k[1]))[:25]:
            print(f"   REMOVED {list(r)} on {len(ls)}: {ls[:70 if other == 'head' else 4]}")
        for l, g, r in gained[:60 if other == "head" else 6]:
            print(f"   ADDED {l!r}: +{g} -{r}")

print("\n#### head across versions, words with their descriptions")
for ref in [b for b in boxes if "42" in b or "26" in b or "24" in b]:
    for b in boxes:
        if b == ref:
            continue
        diff = [l for l in asked if data[b]["head"].get(l) != data[ref]["head"].get(l)]
        print(f"{b} against {ref}: {len(diff)} lines differ")
        for l in diff[:25]:
            x, y = data[b]["head"].get(l, []), data[ref]["head"].get(l, [])
            print(f"   {l!r}: only {b} {[o[:40] for o in x if o not in y][:6]}, only {ref} {[o[:40] for o in y if o not in x][:6]}")
