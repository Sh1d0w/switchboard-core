#!/bin/sh
# ci-tier.sh: which tests a CI run gets, from the event and the changed files (one a line, on stdin):
#   fast   a draft pull request
#   docs   a ready one that only changes docs/ and the top-level *.md files
#   full   anything else: a ready request, a run by hand, a release
#
#   git diff --no-renames --name-only BASE HEAD | scripts/ci-tier.sh EVENT DRAFT
set -eu

event=${1:?the event: pull_request, workflow_dispatch…} draft=${2:-}
if [ "$event" != pull_request ]; then echo full; exit 0; fi
if [ "$draft" = true ]; then echo fast; exit 0; fi

tier=full
while IFS= read -r file; do
  case $file in
    *.go) echo full; exit 0 ;;
    docs/*) tier=docs ;;
    */*) echo full; exit 0 ;;
    *.md) tier=docs ;;
    *) echo full; exit 0 ;;
  esac
done
echo "$tier" # (no changed files at all: full)
