package ui

import (
	"os"
	"syscall"
	"unsafe"
)

// The terminal, for every command that asks or draws: whether a file is one, its size, and
// echo off while a secret is typed. (The standard library only: internal/ui imports nothing
// else.)

func termios(fd uintptr) (syscall.Termios, error) {
	var t syscall.Termios
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TCGETS, uintptr(unsafe.Pointer(&t))); e != 0 {
		return t, e
	}
	return t, nil
}

func setTermios(fd uintptr, t *syscall.Termios) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TCSETS, uintptr(unsafe.Pointer(t))); e != 0 {
		return e
	}
	return nil
}

// IsTerminal reports whether f is a terminal.
func IsTerminal(f *os.File) bool {
	if f == nil {
		return false
	}
	_, err := termios(f.Fd())
	return err == nil
}

// TermSize is the terminal f's columns and rows; 0, 0 when f isn't one.
func TermSize(f *os.File) (cols, rows int) {
	if f == nil {
		return 0, 0
	}
	var ws struct{ Row, Col, X, Y uint16 }
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&ws))); e != 0 {
		return 0, 0
	}
	return int(ws.Col), int(ws.Row)
}

// NoEcho turns the terminal f's echo off (line editing and Ctrl+C stay on) until restore,
// which may be called more than once.
func NoEcho(f *os.File) (restore func(), err error) {
	fd := f.Fd()
	old, err := termios(fd)
	if err != nil {
		return nil, err
	}
	quiet := old
	quiet.Lflag &^= syscall.ECHO
	quiet.Lflag |= syscall.ICANON | syscall.ISIG
	if err := setTermios(fd, &quiet); err != nil {
		return nil, err
	}
	return func() { _ = setTermios(fd, &old) }, nil
}

// SaveTerminal keeps the terminal f's settings as they are now; restore puts them back.
func SaveTerminal(f *os.File) (restore func(), err error) {
	fd := f.Fd()
	old, err := termios(fd)
	if err != nil {
		return nil, err
	}
	return func() { _ = setTermios(fd, &old) }, nil
}
