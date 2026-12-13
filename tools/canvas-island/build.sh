#!/usr/bin/env bash
# Regenerate the committed Template Canvas island bundle (ADR-0012 canvas
# amendment, #1077 slice 2).
#
# The artifact in internal/ui/static/vendor/canvas-island/ is vendored the
# way htmx.min.js and the code island are: a prebuilt third-party artifact,
# committed. Development and CI never build JavaScript — this script exists
# only for version bumps, run by hand, and its output is reviewed like any
# other diff.
#
# Usage:  cd tools/canvas-island && npm ci && npm run build
set -euo pipefail
cd "$(dirname "$0")"

OUT=../../internal/ui/static/vendor/canvas-island
mkdir -p "$OUT"

./node_modules/.bin/esbuild src/entry.js \
  --bundle --minify --format=iife --global-name=HarmostesCanvasIsland \
  --loader:.js=jsx \
  --define:process.env.NODE_ENV='"production"' \
  --outfile="$OUT/canvas-island.js"
# CSS imported from @xyflow/react's ESM tree is collected into one
# stylesheet beside the outfile automatically.
cp node_modules/@xyflow/react/LICENSE "$OUT/LICENSE.@xyflow-react" 2>/dev/null || true
cp node_modules/@dagrejs/dagre/LICENSE "$OUT/LICENSE.@dagrejs-dagre" 2>/dev/null || \
  cp node_modules/@dagrejs/dagre/LICENSE-MIT.txt "$OUT/LICENSE.@dagrejs-dagre" 2>/dev/null || true

echo "bundle written to $OUT:"
ls -la "$OUT"
