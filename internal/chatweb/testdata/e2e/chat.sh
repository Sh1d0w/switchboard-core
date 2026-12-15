#!/bin/sh
# A stand-in chat for the browser's end-to-end test (e2e_linux_test.go): runs its arguments in an
# empty network namespace of their own with the loopback up, as a chat container's runner has
# its own loopback and nothing else of the machine's. The runner's relays then run in it
# (chat.mjs).
exec unshare --user --map-root-user --net --kill-child sh -c 'ip link set lo up && exec "$@"' sh "$@"
