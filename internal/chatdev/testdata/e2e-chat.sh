#!/bin/bash
# A stand-in chat for TestE2E (SB_ANDROID_E2E_CHAT): runs its arguments in an empty network and
# pid namespace of their own (everything it started ends with it) with the runner's real adb
# relay (runner/adbrelay.ts) from 127.0.0.1:5555 to $SOCK. adb must be on PATH; node too. As
# root (the units' user is another).
runner=$(cd "$(dirname "$0")/../../../runner" && pwd)
exec unshare --net --pid --fork --kill-child bash -c '
ip link set lo up
node --experimental-strip-types --no-warnings --input-type=module -e "const { relayADB } = await import(process.argv[1]); await relayADB(process.env.SOCK);" "$0/adbrelay.ts" &
for i in $(seq 1 50); do (exec 3<>/dev/tcp/127.0.0.1/5555) 2>/dev/null && break; sleep 0.1; done
"$@"' "$runner" "$@"
