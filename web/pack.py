"""Pack an index directory into one gzip bundle for the web demo.

Usage: python3 web/pack.py <index dir> <out.bin.gz>
Format: repeated [u16 name length][name][u32 size][bytes], little-endian.
"""
import gzip, os, struct, sys

src, out = sys.argv[1], sys.argv[2]
with gzip.open(out, "wb", compresslevel=9) as f:
    for name in sorted(os.listdir(src)):
        data = open(os.path.join(src, name), "rb").read()
        nb = name.encode()
        f.write(struct.pack("<H", len(nb)) + nb + struct.pack("<I", len(data)) + data)
