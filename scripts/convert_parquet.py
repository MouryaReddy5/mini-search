"""Convert a Hugging Face Wikipedia parquet shard to JSONL (id, title, text).

Usage:
    python -I scripts/convert_parquet.py INPUT.parquet OUTPUT.jsonl [--limit N]

Rows are written in file order, so the first N lines of the output are the
same N documents every time. Needs pyarrow; nothing else.
"""

import argparse
import json

import pyarrow.parquet as pq


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("input")
    ap.add_argument("output")
    ap.add_argument("--limit", type=int, default=0, help="stop after N rows (0 = all)")
    args = ap.parse_args()

    pf = pq.ParquetFile(args.input)
    n = 0
    raw = 0
    with open(args.output, "w", encoding="utf-8") as out:
        for batch in pf.iter_batches(batch_size=4096, columns=["id", "title", "text"]):
            cols = batch.to_pydict()
            for doc_id, title, text in zip(cols["id"], cols["title"], cols["text"]):
                out.write(json.dumps({"id": doc_id, "title": title, "text": text}, ensure_ascii=False))
                out.write("\n")
                n += 1
                raw += len(title.encode("utf-8")) + len(text.encode("utf-8"))
                if args.limit and n >= args.limit:
                    break
            if args.limit and n >= args.limit:
                break
    print(f"wrote {n} documents, {raw / 1e6:.1f} MB of title+text (UTF-8) to {args.output}")


if __name__ == "__main__":
    main()
