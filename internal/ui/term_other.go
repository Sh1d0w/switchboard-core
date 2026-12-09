//go:build !linux

package ui

import (
	"errors"
	"os"
)

// (swbctl is built for Linux; elsewhere it never asks and never draws: secrets come on stdin)

func IsTerminal(*os.File) bool { return false }

func TermSize(*os.File) (cols, rows int) { return 0, 0 }

func NoEcho(*os.File) (restore func(), err error) {
	return nil, errors.New("can't turn the echo off here")
}

func NoEchoFresh(f *os.File) (restore func(), err error) { return NoEcho(f) }

func SaveTerminal(*os.File) (restore func(), err error) {
	return nil, errors.New("not a terminal here")
}

const CanPoll = false

func WaitReadable(*os.File) {}

func Readable(*os.File) bool { return true }
