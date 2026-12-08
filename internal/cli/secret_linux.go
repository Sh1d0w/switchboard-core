package cli

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

func isTerminal(f *os.File) bool { return ui.IsTerminal(f) }

// readNoEcho reads one line from the terminal f with echo off (ui.NoEcho, the setup's too),
// and turns echo back on after, also when a signal ends swbctl meanwhile (Ctrl+C: exit 130;
// SIGTERM, SIGQUIT, SIGHUP: 128 + the signal).
func readNoEcho(f *os.File) (string, error) {
	b, err := readNoEchoBytes(f)
	s := string(b)
	ui.Zero(b)
	return s, err
}

// readNoEchoBytes is readNoEcho into bytes only (a secret the caller zeroes).
func readNoEchoBytes(f *os.File) ([]byte, error) {
	sig := make(chan os.Signal, 1)
	done := make(chan struct{})
	defer func() { close(done); signal.Stop(sig) }()
	return ui.ReadHidden(f, func(restore func()) {
		signal.Notify(sig, os.Interrupt, syscall.SIGTERM, syscall.SIGQUIT, syscall.SIGHUP)
		go func() {
			select {
			case s := <-sig:
				restore()
				fmt.Fprintln(secretOut)
				code := 130
				if n, ok := s.(syscall.Signal); ok {
					code = 128 + int(n)
				}
				os.Exit(code)
			case <-done:
			}
		}()
	})
}
