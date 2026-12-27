#!/bin/sh
# Tests for ci-tier.sh: sh scripts/ci-tier_test.sh
set -eu

tier="$(dirname -- "$0")/ci-tier.sh"
fails=0
check() { # want event draft files…
  want=$1 event=$2 draft=$3; shift 3
  got=$(for f in "$@"; do echo "$f"; done | sh "$tier" "$event" "$draft")
  if [ "$got" != "$want" ]; then
    echo "FAIL: $event draft=$draft $*: $got, want $want"; fails=$((fails + 1))
  fi
}

check fast pull_request true internal/core/engine.go
check fast pull_request true docs/TESTING.md
check full pull_request false internal/core/engine.go
check full pull_request false docs/TESTING.md internal/core/engine.go
check full pull_request false internal/core/engine.go docs/TESTING.md
check docs pull_request false docs/TESTING.md docs/site/reference/compat.json README.md
check full pull_request false internal/core/skills/plan-format/SKILL.md
check full pull_request false docs/site/index.md docs/site/guide.go
check full pull_request false Makefile
check full pull_request false
check full workflow_dispatch '' docs/TESTING.md
check full workflow_dispatch ''

[ "$fails" = 0 ] || exit 1
echo "ci-tier.sh: ok"
