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

// tcsetsf sets the termios after discarding the input not read yet (TCSAFLUSH): TCSETS+2 on
// every Linux CPU.
const tcsetsf = syscall.TCSETS + 2

// setTermios sets the terminal's termios; req is TCSETS, or tcsetsf to drop the input not read
// yet first.
func setTermios(fd, req uintptr, t *syscall.Termios) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, fd, req, uintptr(unsafe.Pointer(t))); e != 0 {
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
func NoEcho(f *os.File) (restore func(), err error) { return noEcho(f, syscall.TCSETS) }

// NoEchoFresh is NoEcho that drops what was typed and not read yet (TCSAFLUSH, as getpass
// does): a line begun before the secret was asked, or typed ahead, is never the secret. (Not
// for a secret that may follow another on stdin, pasted with it.)
func NoEchoFresh(f *os.File) (restore func(), err error) { return noEcho(f, tcsetsf) }

func noEcho(f *os.File, req uintptr) (restore func(), err error) {
	fd := f.Fd()
	old, err := termios(fd)
	if err != nil {
		return nil, err
	}
	quiet := old
	quiet.Lflag &^= syscall.ECHO
	quiet.Lflag |= syscall.ICANON | syscall.ISIG
	if err := setTermios(fd, req, &quiet); err != nil {
		return nil, err
	}
	return func() { _ = setTermios(fd, syscall.TCSETS, &old) }, nil
}

// SaveTerminal keeps the terminal f's settings as they are now; restore puts them back.
func SaveTerminal(f *os.File) (restore func(), err error) {
	fd := f.Fd()
	old, err := termios(fd)
	if err != nil {
		return nil, err
	}
	return func() { _ = setTermios(fd, syscall.TCSETS, &old) }, nil
}

// CanPoll says whether WaitReadable and Readable work here.
const CanPoll = true

// WaitReadable waits until a read of f returns without waiting (something to read, its end, or
// an error to report), while f has no other reader. Signals don't end the wait.
func WaitReadable(f *os.File) { poll(f, nil) }

// Readable says, without waiting, whether a read of f returns without waiting (as
// WaitReadable).
func Readable(f *os.File) bool { return poll(f, &syscall.Timespec{}) }

// poll waits for f to be readable, at most timeout (nil: as long as it takes). (Through
// SyscallConn: f, closed meanwhile, keeps its descriptor until the wait ends.)
func poll(f *os.File, timeout *syscall.Timespec) bool {
	rc, err := f.SyscallConn()
	if err != nil {
		return true // (the read reports it)
	}
	ready := true
	err = rc.Read(func(fd uintptr) bool {
		pfd := struct {
			fd              int32
			events, revents int16
		}{fd: int32(fd), events: 0x1 /* POLLIN */}
		for {
			n, _, e := syscall.Syscall6(syscall.SYS_PPOLL, uintptr(unsafe.Pointer(&pfd)), 1, uintptr(unsafe.Pointer(timeout)), 0, 0, 0)
			if e != syscall.EINTR {
				ready = e != 0 || n > 0 // (an error: the read reports it)
				return true
			}
		}
	})
	return ready || err != nil
}
