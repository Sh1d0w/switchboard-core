package cli

import (
	"strconv"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/ui/jsonui"
)

// events is the --json view of the release commands (`release fetch`, `server update`): NDJSON
// on stdout through jsonui.Stream, the setup's own writer (docs/site/reference/setup-protocol.md):
// first {"type":"hello","schema":1,"swbctl":…,"command":…}, then progress
// {"type":"progress","id":"download","done":…,"total":…}, one result, and {"type":"done"} or
// {"type":"error","message":…,"code":…}. A reader ignores types and fields it doesn't know.
// Nothing else is written to stdout; stderr is free text.
type events struct {
	s *jsonui.Stream // nil: not --json (every method does nothing)
}

// emit writes one event: its type, then the fields in the order given (name, value, …).
func (e *events) emit(typ string, kv ...any) {
	if e == nil || e.s == nil {
		return
	}
	_ = e.s.Event(typ, kv...)
}

func (e *events) hello(command string) {
	if e == nil || e.s == nil {
		return
	}
	_ = e.s.Hello(core.SetupSchema, core.Build, command)
}

// fail ends a --json run with an error event; the error still ends swbctl with exit 1 (and its
// stderr line).
func (e *events) fail(err error) error {
	if err == nil || e == nil || e.s == nil {
		return err
	}
	code := ExitFailed
	if _, ok := err.(*usageError); ok {
		code = ExitUsage
	}
	_ = e.s.Fail(err.Error(), code)
	return err
}

// progress reports bytes of id (download, upload), at most every 200 ms (release's reader
// throttles) and at the end.
func (e *events) progress(id string) func(done, total int64) {
	return func(done, total int64) {
		if e != nil && e.s != nil {
			_ = e.s.Progress(id, done, total)
		}
	}
}

// jsonFlags reads --json and --schema N off args (anywhere) and returns the rest. A schema this
// swbctl doesn't speak is a usage error.
func jsonFlags(args []string) (json bool, rest []string, err error) {
	for i := 0; i < len(args); i++ {
		switch a := args[i]; a {
		case "--json", "-json":
			json = true
		case "--schema", "-schema":
			if i+1 >= len(args) {
				return false, nil, usagef("--schema needs a number")
			}
			i++
			if n, err := strconv.Atoi(args[i]); err != nil || n != core.SetupSchema {
				return false, nil, usagef("this swbctl speaks schema %d of the --json protocol, not %s", core.SetupSchema, args[i])
			}
		default:
			rest = append(rest, a)
		}
	}
	return json, rest, nil
}
