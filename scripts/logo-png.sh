#!/bin/sh
# Renders docs/images/logo.png, the 512x512 PNG of docs/images/logo.svg that the GitHub App setup
# pages offer for the app's logo (GitHub takes PNG, JPG or GIF under 1 MB, not SVG). The tile's
# colour fills the corners: GitHub rounds or crops the badge itself, and transparent corners would
# show its badge background colour instead. Run it after changing the SVG and commit both.
set -eu
cd "$(dirname "$0")/.."
command -v rsvg-convert >/dev/null || { echo "scripts/logo-png.sh: needs rsvg-convert (librsvg)" >&2; exit 1; }
rsvg-convert -w 512 -h 512 -b '#7aa2f7' -o docs/images/logo.png docs/images/logo.svg
