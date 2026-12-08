package daemon

import (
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
