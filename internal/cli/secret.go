package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// Secrets (provider keys, connected tools' keys, project secrets) never need to be on the
// command line, where they land in the shell's history and in the process list: they're asked
// for without echo on a terminal, or read as one line from stdin (--key-stdin). A secret given
// as a flag still works, for scripts, with a warning.

var (
	secretIn  io.Reader = os.Stdin
	secretOut io.Writer = os.Stderr
	// stdinTerminal and stderrTerminal say whether stdin and stderr are terminals (tests change
	// them): a secret is asked for only when both are, so the prompt is seen.
	stdinTerminal  = func() bool { f, ok := secretIn.(*os.File); return ok && isTerminal(f) }
	stderrTerminal = func() bool { f, ok := secretOut.(*os.File); return ok && isTerminal(f) }
	// readHidden reads one line from the terminal without echo (tests change it).
	readHidden = func() (string, error) {
		f, ok := secretIn.(*os.File)
		if !ok {
			return "", errors.New("stdin isn't a terminal")
		}
		return readNoEcho(f)
	}
)

// argvWarning is the stderr line for a secret given on the command line (as flag, or as an
// argument when flag is "--value").
func argvWarning(flag string) {
	switch flag {
	case "--value":
		fmt.Fprintf(secretOut, "warning: a value on the command line puts the secret in your shell history and the process list; leave it out to be asked, or pass --value-stdin\n")
	default:
		fmt.Fprintf(secretOut, "warning: %s puts the secret in your shell history and the process list; leave it out to be asked, or pass %s-stdin\n", flag, flag)
	}
}

// maxSecret bounds a secret read from stdin.
const maxSecret = 1 << 20

// readAll reads all of stdin (a secret of several lines: a licence file, a PEM key), without
// one trailing line ending. More than maxSecret is an error, never cut short.
func readAll(r io.Reader) (string, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxSecret+1))
	if err != nil {
		return "", err
	}
	if len(b) > maxSecret {
		return "", fmt.Errorf("stdin holds over %d KB: not a secret", maxSecret>>10)
	}
	v := strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
	if v == "" {
		return "", errors.New("nothing on stdin")
	}
	return v, nil
}

// readLine reads one line of stdin, without its line ending.
func readLine(r io.Reader) (string, error) {
	line, err := bufio.NewReader(r).ReadString('\n')
	if err != nil && !(errors.Is(err, io.EOF) && line != "") {
		if errors.Is(err, io.EOF) {
			return "", errors.New("nothing on stdin")
		}
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// secretArg resolves a secret from its flag (given: warned), its -stdin flag, or a prompt
// without echo when stdin and stderr are both terminals. asked is false when there was no way
// to get it (no flag, stdin not a terminal): the caller decides whether that's fine. With stdin
// a terminal but stderr not (2>file, or captured by $(…)), a prompt would be unseen and wait
// for ever: that is a usage error naming the flag.
func secretArg(flagName, flagValue string, fromStdin bool, prompt string) (value string, asked bool, err error) {
	switch {
	case flagValue != "" && fromStdin:
		return "", false, usagef("give %s or %s-stdin, not both", flagName, flagName)
	case flagValue != "":
		argvWarning(flagName)
		return flagValue, true, nil
	case fromStdin && stdinTerminal():
		// typed: without echo (one line), with the prompt when it can be seen
		if stderrTerminal() {
			fmt.Fprint(secretOut, prompt)
		}
		v, err := readHidden()
		if stderrTerminal() {
			fmt.Fprintln(secretOut)
		}
		return strings.TrimSpace(v), true, err
	case fromStdin && (flagName == "--value" || flagName == "--password"):
		v, err := readAll(secretIn) // (a project secret, or a registry's key file, may have several lines)
		return v, true, err
	case fromStdin:
		v, err := readLine(secretIn)
		return v, true, err
	case stdinTerminal() && !stderrTerminal():
		return "", false, usagef("can't ask for %s here: stderr isn't a terminal, so the question wouldn't show; pass it with %s-stdin "+
			"(or give stdin from elsewhere, </dev/null for none)", strings.TrimPrefix(flagName, "--"), flagName)
	case stdinTerminal():
		fmt.Fprint(secretOut, prompt)
		v, err := readHidden()
		fmt.Fprintln(secretOut)
		return strings.TrimSpace(v), true, err
	}
	return "", false, nil
}
