package ui

import "sync"

// A view that changes the terminal (the terminal UI: raw mode, its own screen) registers how
// to give it back; a panic in any goroutine of the setup deferring Recover gives it back
// before the program ends, so the shell isn't left without echo on another screen.
var guard struct {
	sync.Mutex
	next    int
	restore map[int]func()
}

// OnPanic adds restore, run when a goroutine deferring Recover panics (or RestoreTerminal is
// called); remove takes it off again.
func OnPanic(restore func()) (remove func()) {
	guard.Lock()
	defer guard.Unlock()
	if guard.restore == nil {
		guard.restore = map[int]func(){}
	}
	id := guard.next
	guard.next++
	guard.restore[id] = restore
	return func() {
		guard.Lock()
		defer guard.Unlock()
		delete(guard.restore, id)
	}
}

// RestoreTerminal runs every OnPanic function now (once each).
func RestoreTerminal() {
	guard.Lock()
	fs := guard.restore
	guard.restore = nil
	guard.Unlock()
	for _, f := range fs {
		f()
	}
}

// Recover, deferred first thing in a goroutine: a panic gives the terminal back and then goes
// on as a panic (its stack printed, exit 2).
func Recover() {
	if r := recover(); r != nil {
		RestoreTerminal()
		panic(r)
	}
}
