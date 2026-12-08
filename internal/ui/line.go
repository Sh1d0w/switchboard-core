package ui

import (
	"errors"
	"io"
	"os"
	"unicode"
	"unicode/utf8"
)

// ReadLine reads one line from r, a byte at a time (nothing past the newline is taken: the next
// secret may follow it on stdin), into bytes only (a secret the caller zeroes); '\r' is
// dropped. A last line without a newline counts; at the end with nothing read, the error.
func ReadLine(r io.Reader) ([]byte, error) {
	var buf []byte
	b := make([]byte, 1)
	for {
		n, err := r.Read(b)
		if n == 1 {
			switch b[0] {
			case '\n':
				if buf == nil {
					buf = []byte{}
				}
				return buf, nil
			case '\r':
			default:
				buf = append(buf, b[0])
			}
		}
		if err != nil {
			if len(buf) > 0 {
				return buf, nil
			}
			return nil, err
		}
	}
}

// ReadHidden reads one line from the terminal f with its echo off (NoEcho), and turns the echo
// back on after. hold, when given, gets the restore first: whoever may end the program
// meanwhile (a signal) puts the echo back with it.
func ReadHidden(f *os.File, hold func(restore func())) ([]byte, error) {
	restore, err := NoEcho(f)
	if err != nil {
		return nil, err
	}
	defer restore()
	if hold != nil {
		hold(restore)
	}
	b, err := ReadLine(f)
	if err != nil {
		return nil, errors.New("no answer")
	}
	return b, nil
}

// Capital is s with its first letter upper case.
func Capital(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	if n == 0 || r == utf8.RuneError {
		return s
	}
	return string(unicode.ToUpper(r)) + s[n:]
}
