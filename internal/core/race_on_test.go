//go:build race

package core

// raceOn: the tests run with the race detector (go test -race), which makes CPU-bound work
// 5–20× slower: timing limits are scaled by it.
const raceOn = true
