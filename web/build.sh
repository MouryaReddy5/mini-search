#!/bin/sh
# Build the in-browser demo: a WebAssembly build of the engine plus a
# small prebuilt index, both gzipped. Output goes to web/dist/.
set -eu
cd "$(dirname "$0")/.."
mkdir -p data/demo web/dist
python3 web/make_demo.py data/wiki.jsonl data/demo/demo.jsonl 10000 420
rm -rf data/demo/idx
go run ./cmd/minisearch index -dir data/demo/idx -input data/demo/demo.jsonl -force-merge 1 >/dev/null
python3 web/pack.py data/demo/idx web/dist/index.bin.gz
GOOS=js GOARCH=wasm go build -trimpath -ldflags="-s -w" -o web/dist/engine.wasm ./cmd/wasm
gzip -9f web/dist/engine.wasm
cp web/memfs.js "$(go env GOROOT)/misc/wasm/wasm_exec.js" web/dist/
ls -l web/dist
