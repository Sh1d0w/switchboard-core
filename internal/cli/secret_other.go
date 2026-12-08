//go:build !linux

package cli

import (
	"errors"
	"os"
)

// (swbctl is built for Linux; elsewhere it never asks, and secrets come with --…-stdin)
func isTerminal(*os.File) bool { return false }

func readNoEcho(*os.File) (string, error) {
	return "", errors.New("can't ask without echo here: pass the secret on stdin")
}

func readNoEchoBytes(*os.File) ([]byte, error) {
	return nil, errors.New("can't ask without echo here: pass the secret on stdin")
}
