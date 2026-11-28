"""Pick the demo corpus for the in-browser search: the N longest articles
(a rough proxy for well-covered topics), each cut to its lead sentences.

Usage: python3 web/make_demo.py data/wiki.jsonl data/demo/demo.jsonl [N] [chars]
"""
import heapq, json, sys

src, dst = sys.argv[1], sys.argv[2]
n = int(sys.argv[3]) if len(sys.argv) > 3 else 10000
limit = int(sys.argv[4]) if len(sys.argv) > 4 else 420

heap = []
with open(src) as f:
    for i, line in enumerate(f):
        size = len(json.loads(line)["text"])
        item = (size, i, line)
        if len(heap) < n:
            heapq.heappush(heap, item)
        elif size > heap[0][0]:
            heapq.heapreplace(heap, item)

with open(dst, "w") as out:
    for _, _, line in sorted(heap, key=lambda x: x[1]):
        d = json.loads(line)
        t = d["text"]
        if len(t) > limit:
            cut = t.rfind(". ", 0, limit)
            t = t[: cut + 1] if cut > limit // 3 else t[:limit]
        d["text"] = t
        out.write(json.dumps(d, ensure_ascii=False) + "\n")
