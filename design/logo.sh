#!/usr/bin/env bash
#
# Regenerates the site's icons in web/ from the design sources.
#
#   cd design && ./logo.sh
#
# Everything this writes into web/ is derived, so never edit those by hand.
# logo.svg is cropped tight to its artwork and the crop is read back out of
# its viewBox below, so there are no coordinates in here to go stale when the
# artwork is edited.
#
# Needs: inkscape, imagemagick.

set -euo pipefail

out=../web

command -v inkscape >/dev/null || { echo "inkscape not found" >&2; exit 1; }
command -v magick   >/dev/null || { echo "imagemagick not found" >&2; exit 1; }
[ -f logo.svg ] || { echo "no logo.svg here -- run this from the design folder" >&2; exit 1; }

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

read -r _ _ lw lh < <(sed -n 's/.*viewBox="\([^"]*\)".*/\1/p' logo.svg | head -1)
side=$(awk -v w="$lw" -v h="$lh" 'BEGIN { printf "%g\n", (w > h) ? w : h }')

# 1. The SVG icon: the mark on a square canvas. Widening width/height without
#    touching the viewBox pads the mark rather than stretching it, and leaves
#    the file resolution-independent.
sed -E \
  -e "0,/ width=/s/ width=\"[^\"]*\"/ width=\"$side\"/" \
  -e "0,/ height=/s/ height=\"[^\"]*\"/ height=\"$side\"/" \
  logo.svg > "$out/favicon.svg"
echo "  favicon.svg   mark on a ${side}x${side} square"

# 2. One big square master, rendered from the vector and padded (not stretched)
#    to square. Every raster icon below is a resize of this. It is rendered
#    from logo.svg rather than favicon.svg because Inkscape does not letterbox
#    a viewBox into a squarer viewport the way a browser does -- it would
#    stretch the mark. logo.svg's page is the mark exactly, so no crop here.
inkscape logo.svg -o "$tmp/mark.png" -w 512 2>/dev/null
magick "$tmp/mark.png" -background none -gravity center -extent 512x512 "$tmp/square.png"

# 3. PNGs. Google asks for a square that is a multiple of 48 for the icon it
#    shows beside a search result, so both of these are. 192 doubles as the
#    apple-touch-icon.
magick "$tmp/square.png" -resize 192x192 "$out/favicon.png"
echo "  favicon.png   192x192"
magick "$tmp/square.png" -resize 96x96 "$out/favicon-96.png"
echo "  favicon-96.png 96x96"

# 4. Multi-size .ico for /favicon.ico, which older clients request directly.
magick "$tmp/square.png" -define icon:auto-resize=48,32,16 "$out/favicon.ico"
echo "  favicon.ico   16, 32, 48"

# 5. The mark at its own proportions, for the header, where it sits above live
#    text rather than in a square slot.
cp logo.svg "$out/logo.svg"
echo "  logo.svg      (copy of design/logo.svg)"
