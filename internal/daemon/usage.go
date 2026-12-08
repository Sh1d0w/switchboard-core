package daemon

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
)

// Stdout and Stderr are where the verbs' answers and progress go (swbctl's Main sets them to
// its own; the server's and machine's logs stay on the log package).
var Stdout, Stderr io.Writer = os.Stdout, os.Stderr

// UsageError is a command line the verb can't take: swbctl exits 2 on it.
type UsageError struct{ msg string }

func (e *UsageError) Error() string { return e.msg }

func usageErr(format string, a ...any) error { return &UsageError{fmt.Sprintf(format, a...)} }

// parseFlags parses a verb's flags without ever exiting the process: -h, -help or --help print
// the verb's usage and flags on Stdout and return flag.ErrHelp (swbctl exits 0, the verb does
// nothing); any other flag error is a UsageError (exit 2).
func parseFlags(fs *flag.FlagSet, args []string) error {
	fs.Init(fs.Name(), flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	err := fs.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		fs.SetOutput(Stdout)
		fs.Usage()
		return flag.ErrHelp
	}
	if err != nil {
		return usageErr("swbctl %s: %v", fs.Name(), err)
	}
	return nil
}
