#!/usr/bin/env bash
# Checkpoint A smoke test: runs the verification checklist end to end against a real
# OpenAI-compatible endpoint, using an isolated server (`swbctl serve`: own port, data and
# runtime dirs), so it never touches your normal Switchboard state.
#
#   scripts/smoke.sh [endpoint]      default endpoint: http://localhost:8000/v1
#   SMOKE_MACHINE=1 scripts/smoke.sh  the same, with every chat on a second machine (a
#                                     machine agent on this computer, own data and runtime)
#
#   SMOKE_PORT=7799 scripts/smoke.sh  another port for the isolated server (default 7788)
#
# Results are checked inside throwaway containers (never with host git/go in
# agent-written directories).
# (`check && ok … || bad …` throughout: ok only counts and prints, so bad never follows it)
# shellcheck disable=SC2015
set -uo pipefail

ROOT="$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)"
ENDPOINT="${1:-http://localhost:8000/v1}"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/sbsmoke.XXXXXX")"
export XDG_DATA_HOME="$WORK/data"
PORT="${SMOKE_PORT:-7788}"
export SB_ADDR="http://127.0.0.1:$PORT"
RUN="${XDG_RUNTIME_DIR:-/tmp}/sbsmoke-$$"
SB="$ROOT/bin/swbctl"
PASS=0 FAIL=0
RESULTS=()

ok()   { PASS=$((PASS+1)); RESULTS+=("PASS  $1"); printf '\033[32m✓ %s\033[0m\n' "$1"; }
bad()  { FAIL=$((FAIL+1)); RESULTS+=("FAIL  $1${2:+ — $2}"); printf '\033[31m✗ %s %s\033[0m\n' "$1" "${2:-}"; }
step() { printf '\n\033[1m== %s\033[0m\n' "$1"; }

cleanup() {
  [ -n "${MPID:-}" ] && kill "$MPID" 2>/dev/null
  [ -n "${DPID:-}" ] && kill "$DPID" 2>/dev/null
  for p in ${PROJ:-} ${PP:-}; do # every project this run created
    docker ps -aq --filter label=switchboard=1 --filter "label=switchboard.project=$p" | xargs -r docker rm -f >/dev/null 2>&1
    docker images -q "switchboard/p-$p" | xargs -r docker rmi -f >/dev/null 2>&1
  done
  rm -rf "$RUN" "$RUN-m"
  if [ "$FAIL" -eq 0 ]; then
    chmod -R u+w "$WORK" 2>/dev/null; rm -rf "$WORK" # (agents' files may be read-only, e.g. Go's module cache)
  else
    echo "logs and data kept in $WORK"
  fi
}
trap cleanup EXIT

# inspect runs a command in a throwaway container over the project's git mirror.
inspect() {
  docker run --rm --network none -u "$(id -u):$(id -g)" -v "$XDG_DATA_HOME/switchboard/projects/$PROJ/repos:/r:ro" \
    -e HOME=/tmp "$IMAGE" bash -c "$1"
}

# log_has <chat> <pattern>: the transcript of a chat matches the pattern.
# (capture first: with pipefail, grep -q exiting early would SIGPIPE the writer and fail)
log_has() { local out; out=$("$SB" log "$1" 2>/dev/null | sed 's/\x1b\[[0-9;]*m//g'); grep -qiE "$2" <<<"$out"; }

# stamped like `make build` (scripts/version.sh): this writes bin/, so an unstamped "dev" build
# would replace the one `make build` left there
( cd "$ROOT" && v="$(scripts/version.sh)" && m="$(go list -m)" && go build -ldflags "-X $m/internal/core.Build=$v" -o bin/swbctl ./cmd/swbctl ) || { echo "build failed"; exit 1; }
# (after the build, which keeps Go's own cache: nothing below reads your config or cache)
export XDG_CONFIG_HOME="$WORK/config" XDG_CACHE_HOME="$WORK/cache"
# the daemon runs its built-in runner and base image (as an installed one does)
start_daemon() {
  "$ROOT/bin/swbctl" serve -addr "127.0.0.1:$PORT" -run "$RUN" >>"$WORK/daemon.log" 2>&1 &
  DPID=$!
  for _ in $(seq 50); do curl -s "$SB_ADDR/api/v1/health" >/dev/null 2>&1 && break; sleep 0.2; done
}
start_machine() {
  SB_SERVER="$SB_ADDR" SB_TOKEN="$MTOK" "$ROOT/bin/swbctl" machine serve -data "$WORK/machine" -run "$RUN-m" >>"$WORK/machine.log" 2>&1 &
  MPID=$!
}
# api METHOD PATH [BODY]: a request as this run's Owner device; confirmed: one that needs a confirmation too
api() { curl -s -X "$1" -H "Authorization: Bearer $TOKEN" ${3:+-d "$3"} "$SB_ADDR/api/v1$2"; }
confirmed() {
  local c; c=$("$SB" auth confirm --purpose smoke --method "$1" --path "/api/v1$2" --body "$3" --secret "$SWB_CONFIRM_SECRET" 2>/dev/null | grep -o "sbd_[0-9a-f]*")
  curl -s -X "$1" -H "Authorization: Bearer $TOKEN" -H "X-Switchboard-Confirm: $c" -d "$3" "$SB_ADDR/api/v1$2"
}
start_daemon
# swbctl keeps the token in this run's config, and confirms with the bootstrap secret
SECRET_FILE="$XDG_DATA_HOME/switchboard/bootstrap-secret"
"$SB" auth claim --secret-file "$SECRET_FILE" --name smoke || { echo "couldn't claim the server"; exit 1; }
SWB_CONFIRM_SECRET="$(cat "$SECRET_FILE")"; export SWB_CONFIRM_SECRET
TOKEN="$("$SB" auth token)"

if [ "${SMOKE_MACHINE:-}" = 1 ]; then
  step "0. Machines: a second machine joins and this one drains"
  MTOK=$(confirmed POST /machines '{"name":"smoke-machine","capacity":4}' | python3 -I -c 'import json,sys; print(json.load(sys.stdin)["token"])')
  api PATCH /machines/local '{"state":"draining"}' >/dev/null
  start_machine
  for _ in $(seq 50); do grep -q "connected to" "$WORK/machine.log" && break; sleep 0.2; done
  grep -q "connected to" "$WORK/machine.log" && ok "machine connected" || bad "machine connected" "$(tail -2 "$WORK/machine.log")"
fi

step "1. Provider: register the endpoint and test the model"
PROV_OUT=$("$SB" provider add smoke "$ENDPOINT" </dev/null 2>&1) && ok "provider registered" || bad "provider registered" "$PROV_OUT"
MODEL=$(echo "$PROV_OUT" | awk '/model /{print $2; exit}')
TEST=$("$SB" models --test "$MODEL" 2>&1)
grep -q '"tools": true' <<<"$TEST" && ok "model calls tools ($MODEL)" || bad "model calls tools" "$(echo "$TEST" | grep note)"

step "2. Project: bootstrap image builds once, then is reused"
cat >"$WORK/bootstrap.sh" <<'EOF'
apt-get update -qq
apt-get install -y -qq --no-install-recommends golang-go >/dev/null
go version
EOF
PROJ=$("$SB" project create smoke-calc --bootstrap-file "$WORK/bootstrap.sh" --env SMOKE_VAR=hello-from-env)
"$SB" project secret "$PROJ" SMOKE_SECRET s3cr3t-smoke-value-91 --scope chat
# a start hook proves it saw its start-only secret (a hash, not the value)
# (the hook has an empty HOME of its own; SB_HOME is the chat's)
# shellcheck disable=SC2016 # (the hook's own text, expanded when it runs)
echo 'printf "%s" "$SMOKE_START" | sha256sum | cut -c1-16 > "$SB_HOME/start-proof"; [ "$HOME" != "$SB_HOME" ] || echo shared-home >> "$SB_HOME/start-proof"' >"$WORK/hook.sh"
"$SB" project set "$PROJ" --start-hook-file "$WORK/hook.sh" >/dev/null
"$SB" project secret "$PROJ" SMOKE_START st4rt-only-value-42 --scope start
"$SB" project build "$PROJ" >"$WORK/build1.log" 2>&1 && grep -q "ready" "$WORK/build1.log" && ok "image built" || bad "image built" "$(tail -3 "$WORK/build1.log")"
T0=$(date +%s%N); "$SB" project build "$PROJ" >"$WORK/build2.log" 2>&1; T1=$(date +%s%N)
MS=$(( (T1 - T0) / 1000000 ))
[ "$MS" -lt 5000 ] && ok "second build reused the image (${MS} ms)" || bad "image reuse" "took ${MS} ms"
IMAGE=$("$SB" project show "$PROJ" | python3 -I -c 'import json,sys; print(json.load(sys.stdin)["project"]["image"])')

step "3. Chat: real work in a container, memory on request, env + secret masking"
timeout 600 "$SB" chat new "$PROJ" --wait "In /work/smoke-calc create a Go module named calc with Add and Sub plus table-driven tests, run go test, and commit. Also remember for this project: we always use table-driven tests." >"$WORK/chat1.log" 2>&1
C1=$(head -1 "$WORK/chat1.log")
inspect "git clone -q /r/smoke-calc.git /tmp/c && cd /tmp/c && git checkout -q sb/$C1 && go test ./... 2>&1" >"$WORK/test1.log" 2>&1 \
  && ok "chat's committed code passes go test (checked in a clean container)" || bad "chat code passes go test" "$(tail -3 "$WORK/test1.log")"
grep -rqi "table" "$XDG_DATA_HOME/switchboard/projects/$PROJ/memory" --include='*.md' && ok "agent wrote the preference to project memory" || bad "memory write"
grep -q "hello-from-env" <<<"$(docker exec "sb-$C1" printenv SMOKE_VAR 2>/dev/null)" && ok "project variable reached the container" || bad "env var in container"
grep -q "s3cr3t-smoke-value-91" <<<"$(docker exec "sb-$C1" printenv SMOKE_SECRET 2>/dev/null)" && ok "chat-scope secret reached the container" || bad "secret in container"
if log_has "$C1" "s3cr3t-smoke-value-91"; then bad "secret never appears raw in the transcript"; else ok "secret never appears raw in the transcript"; fi
WANT=$(printf '%s' st4rt-only-value-42 | sha256sum | cut -c1-16)
[ "$(docker exec "sb-$C1" cat /home/sb/start-proof 2>/dev/null)" = "$WANT" ] && ok "start hook saw its start-only secret" || bad "start secret in the hook"
LEFT=$(docker exec "sb-$C1" sh -c 'ls -A /sb/secrets; printenv SMOKE_START' 2>/dev/null)
[ -z "$LEFT" ] && ok "start secret gone before the agent ran" || bad "start secret outlived the hook" "$LEFT"

step "4. Memory persists into a brand-new chat"
timeout 300 "$SB" chat new "$PROJ" --wait "Without looking at code: what testing convention does this project use? One sentence." >"$WORK/chat2.log" 2>&1
C2=$(head -1 "$WORK/chat2.log")
log_has "$C2" "table" && ok "new chat knows the convention from memory" || bad "memory in new chat"

if [ "${SMOKE_MACHINE:-}" = 1 ]; then
  step "4b. Restarts: the machine agent, then the control plane; the chat's container carries on"
  CID=$(docker inspect -f '{{.Id}}' "sb-$C2" 2>/dev/null)
  kill "$MPID"; wait "$MPID" 2>/dev/null; start_machine
  timeout 300 "$SB" send "$C2" --wait "Reply with exactly: AFTER-AGENT-RESTART" >"$WORK/r1.log" 2>&1
  log_has "$C2" "AFTER-AGENT-RESTART" && [ "$(docker inspect -f '{{.Id}}' "sb-$C2" 2>/dev/null)" = "$CID" ] \
    && ok "same container answers after the agent restarted" || bad "after agent restart" "$(tail -3 "$WORK/r1.log")"
  kill "$DPID"; wait "$DPID" 2>/dev/null; start_daemon
  timeout 300 "$SB" send "$C2" --wait "Reply with exactly: AFTER-PLANE-RESTART" >"$WORK/r2.log" 2>&1
  log_has "$C2" "AFTER-PLANE-RESTART" && [ "$(docker inspect -f '{{.Id}}' "sb-$C2" 2>/dev/null)" = "$CID" ] \
    && ok "same container answers after the control plane restarted" || bad "after control plane restart" "$(tail -3 "$WORK/r2.log")"
fi

step "5. Orchestrator: two agents in parallel, reports, merge, artifact, todos"
timeout 1200 "$SB" chat new "$PROJ" --orchestrator --wait "The calc module is on branch sb/$C1. Use two agents in parallel, each first merging origin/sb/$C1 into its branch: one adds Mul, one adds Div (returns an error on divide by zero), each with table-driven tests. Wait for both reports, then have one more agent merge their two branches, run go test and commit. Write a short plan artifact describing the work." >"$WORK/orch.log" 2>&1
O=$(head -1 "$WORK/orch.log")
"$SB" chats "$PROJ" >"$WORK/tree.txt"
HELPERS=$(grep -c "^  t" "$WORK/tree.txt" || true)
[ "$HELPERS" -ge 2 ] && ok "orchestrator started $HELPERS agents" || bad "agents started" "$(cat "$WORK/tree.txt")"
log_has "$O" "\[report\]|agent .* reported" && ok "agents reported back to the orchestrator" || bad "agent reports"
# the orchestrator has no checkout: one of its agents merged the others' work
KIDS=$(awk -v o="$O" '$1==o{f=1;next} f&&/^  t/{print $1;next} f{exit}' "$WORK/tree.txt" | tr '\n' ' ')
inspect "git clone -q /r/smoke-calc.git /tmp/c && cd /tmp/c && for k in $KIDS; do git checkout -q sb/\$k 2>/dev/null && grep -q 'func Mul' *.go && grep -q 'func Div' *.go && go test ./... 2>&1 && exit 0; done; exit 1" >"$WORK/test2.log" 2>&1 \
  && ok "an agent's merged result has Mul and Div and passes go test" || bad "merged result" "$(tail -4 "$WORK/test2.log")"
grep -q "ar_" <<<"$("$SB" artifacts "$PROJ")" && ok "plan artifact created" || bad "artifact created"
if grep -q '"todos":\[{' <<<"$(api GET "/threads/$O")"; then ok "todo list recorded"
else RESULTS+=("WARN  orchestrator did not write a todo list (model's choice)"); printf '\033[33m! orchestrator did not write a todo list (model choice; not a failure)\033[0m\n'; fi
USAGE=$(api GET "/usage?days=1")
grep -q "\"project_id\":\"$PROJ\"" <<<"$USAGE" && grep -q '"output":[1-9]' <<<"$USAGE" && ok "token usage recorded per project" || bad "token usage recorded" "$USAGE"

step "6. Artifact edits never overwrite each other"
AR=$("$SB" artifacts "$PROJ" | awk '{print $1; exit}')
V=$(api GET "/artifacts/$AR" | python3 -I -c 'import json,sys; print(json.load(sys.stdin)["version"])')
[ "$(curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $TOKEN" -X PUT -d "{\"content\":\"user edit\",\"base_version\":$V}" "$SB_ADDR/api/v1/artifacts/$AR")" = 200 ] && ok "user edit saved as v$((V+1))" || bad "user edit"
[ "$(curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $TOKEN" -X PUT -d "{\"content\":\"stale\",\"base_version\":$V}" "$SB_ADDR/api/v1/artifacts/$AR")" = 409 ] && ok "stale edit rejected (409)" || bad "stale edit rejected"

step "7. Network policy (checked from inside a chat container)"
CT="sb-$C2"
"$SB" send "$C2" "hi" >/dev/null 2>&1; for _ in $(seq 60); do docker inspect "$CT" >/dev/null 2>&1 && break; sleep 1; done; sleep 3
NET=$(docker exec "$CT" sh -c 'curl -s -o /dev/null -w "%{http_code}" https://example.com; echo; curl -s -m5 -o /dev/null -w "%{http_code}" http://192.168.1.1/; echo; curl -s -m5 -o /dev/null -w "%{http_code}" http://100.100.100.100/; echo; curl -s -m5 -o /dev/null --noproxy "*" -w "%{http_code}" https://example.com; echo' 2>/dev/null | tr '\n' ' ')
read -r PUB LAN TAIL DIRECT <<<"$NET"
[ "$PUB" = 200 ] && ok "open mode: public internet works" || bad "public internet" "$NET"
[ "$LAN" = 403 ] && [ "$TAIL" = 403 ] && ok "LAN and tailnet addresses refused" || bad "LAN/tailnet refused" "$NET"
[ "$DIRECT" = 000 ] && ok "no route around the proxy" || bad "proxy bypass" "$NET"
"$SB" project set "$PROJ" --network restricted --allow @npm >/dev/null
for _ in $(seq 10); do # a machine gets the new policy within moments
  R=$(docker exec "$CT" sh -c 'curl -s -o /dev/null -w "%{http_code}" https://registry.npmjs.org/; echo; curl -s -m5 -o /dev/null -w "%{http_code}" https://example.com; echo' 2>/dev/null | tr '\n' ' ')
  read -r NPM EX <<<"$R"
  [ "$EX" != 200 ] && break; sleep 1
done
[ "$NPM" = 200 ] && [ "$EX" != 200 ] && ok "restricted mode: allowlist enforced" || bad "allowlist" "$R"
"$SB" project set "$PROJ" --network open >/dev/null

step "8. Stop tree halts an orchestrator and its agents"
O2=$("$SB" chat new "$PROJ" --orchestrator "Start two agents: one writes a long README about calc, one adds a Pow function with tests. Wait for them.")
for _ in $(seq 120); do grep -q "^  t" <<<"$("$SB" chats "$PROJ" | grep -A9 "^$O2")" && break; sleep 2; done
sleep 5
"$SB" stop "$O2" --tree
sleep 8
"$SB" chats "$PROJ" >"$WORK/tree2.txt"
if grep -qE " (running|starting) " <<<"$(awk -v o="$O2" '$1==o{f=1;print;next} f&&/^  /{print;next} f{exit}' "$WORK/tree2.txt")"; then
  bad "stop tree" "$(cat "$WORK/tree2.txt")"
else
  ok "stop tree left nothing running"
fi

step "9. Push to the real remote: with your message's permission, and with approval"
REMOTE="$WORK/remote.git"
git init -q --bare -b main "$REMOTE" && SEED="$WORK/seed" && git clone -q "$REMOTE" "$SEED" 2>/dev/null
echo "# pushdemo" >"$SEED/README.md" && git -C "$SEED" add -A && git -C "$SEED" -c user.name=t -c user.email=t@t commit -qm init && git -C "$SEED" push -q origin main
# local repositories must live in a folder the repository policy allows
confirmed PUT /settings/repositories "{\"local_folders\":[\"$WORK\"]}" >/dev/null
PP=$("$SB" project create push-demo --repo "app=$REMOTE")
[ -n "$PP" ] && ok "local repository in an allowed folder accepted" || bad "project with a local repository"
timeout 400 "$SB" chat new "$PP" --wait "Create NOTES.md with one line 'hello from switchboard', commit it, and stop." >"$WORK/push0.log" 2>&1
MAIN=$(head -1 "$WORK/push0.log")
timeout 300 "$SB" send "$MAIN" --wait --allow push "Push your branch now." >"$WORK/push1.log" 2>&1
git -C "$REMOTE" rev-parse -q --verify "refs/heads/sb/$MAIN" >/dev/null && ok "pushed to the remote when the message allowed it" || bad "push with permission" "$(tail -3 "$WORK/push1.log")"
grep -q hello <<<"$(git -C "$REMOTE" show "sb/$MAIN:NOTES.md" 2>/dev/null)" && ok "pushed branch contains the agent's commit" || bad "pushed content"
timeout 300 "$SB" chat new "$PP" --wait "Create OTHER.md with one line 'second', commit, then call the push_branch tool." >"$WORK/push2.log" 2>&1
C3=$(head -1 "$WORK/push2.log")
APPROVAL=$("$SB" inbox | awk -v c="$C3" '$0 ~ c && /approval/ {print $1; exit}')
if [ -n "$APPROVAL" ] && ! git -C "$REMOTE" rev-parse -q --verify "refs/heads/sb/$C3" >/dev/null; then
  ok "without permission, the push waited for approval"
  "$SB" approve "$APPROVAL"
  for _ in $(seq 60); do git -C "$REMOTE" rev-parse -q --verify "refs/heads/sb/$C3" >/dev/null && break; sleep 2; done
  git -C "$REMOTE" rev-parse -q --verify "refs/heads/sb/$C3" >/dev/null && ok "approved push reached the remote" || bad "approved push"
else
  bad "push waited for approval" "approval=$APPROVAL"
fi

if [ "${SMOKE_MACHINE:-}" = 1 ]; then
  step "10. Every chat ran on the machine"
  WHERE=$(api GET "/threads" | python3 -I -c 'import json,sys; print(" ".join(sorted({t["machine_id"] for t in json.load(sys.stdin) if t.get("machine_id")})))')
  [[ "$WHERE" == mc_* && "$WHERE" != *" "* ]] && ok "all chats placed on the machine ($WHERE)" || bad "placement" "machines used: $WHERE"
fi

step "11. Deleting gives the disk back"
# (deleting runs in the background: give it a minute)
gone() { ! [ -e "$XDG_DATA_HOME/switchboard/threads/$1" ] && ! [ -e "$WORK/machine/threads/$1" ] && ! docker inspect "sb-$1" >/dev/null 2>&1; }
"$SB" rm "$C1" >/dev/null 2>&1
for _ in $(seq 60); do gone "$C1" && break; sleep 1; done
gone "$C1" && ok "deleted chat: container and workspace gone" || bad "chat cleanup" "$(ls -d "$XDG_DATA_HOME/switchboard/threads/$C1" "$WORK/machine/threads/$C1" 2>/dev/null)"
for _ in $(seq 30); do grep -q "sb/$C1" <<<"$(inspect "git -C /r/smoke-calc.git show-ref" 2>/dev/null)" || break; sleep 1; done
grep -q "sb/$C1" <<<"$(inspect "git -C /r/smoke-calc.git show-ref" 2>/dev/null)" && bad "deleted chat's branch" || ok "deleted chat: branch gone"
"$SB" project rm "$PP" >/dev/null 2>&1
pgone() { ! [ -e "$XDG_DATA_HOME/switchboard/projects/$PP" ] && [ -z "$(docker images -q "switchboard/p-$PP")" ]; }
for _ in $(seq 60); do pgone && break; sleep 1; done
pgone && ok "deleted project: files and image gone" || bad "project cleanup" "$(find "$XDG_DATA_HOME/switchboard/projects/$PP" -mindepth 1 -maxdepth 1 -printf '%f\n' 2>/dev/null | head -3)"

printf '\n\033[1mResult: %d passed, %d failed\033[0m\n' "$PASS" "$FAIL"
printf '%s\n' "${RESULTS[@]}" >"$WORK/results.txt"
[ "$FAIL" -eq 0 ]
