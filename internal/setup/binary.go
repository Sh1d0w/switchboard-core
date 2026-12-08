package setup

import (
	"debug/elf"
	"fmt"
	"io"
	"os"
	"syscall"

	"github.com/Sh1d0w/switchboard-core/internal/release"
)

// elfArch is the CPU a Linux program is built for (amd64, arm64), "" when it isn't a program
// for Linux: a regular file (never opened otherwise: a FIFO would hang), ELF for Linux (or no
// OS named), and an executable, not a shared library: ET_EXEC, or ET_DYN with an interpreter
// (a PIE) or marked a PIE (DF_1_PIE: a static PIE).
func elfArch(path string) string {
	if fi, err := os.Stat(path); err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	f, err := elf.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if f.OSABI != elf.ELFOSABI_NONE && f.OSABI != elf.ELFOSABI_LINUX {
		return ""
	}
	switch f.Type {
	case elf.ET_EXEC:
	case elf.ET_DYN:
		program := false
		for _, p := range f.Progs {
			program = program || p.Type == elf.PT_INTERP
		}
		if flags, err := f.DynValue(elf.DT_FLAGS_1); err == nil {
			for _, v := range flags {
				program = program || elf.DynFlag1(v)&elf.DF_1_PIE != 0
			}
		}
		if !program {
			return ""
		}
	default:
		return ""
	}
	switch f.Machine {
	case elf.EM_X86_64:
		return "amd64"
	case elf.EM_AARCH64:
		return "arm64"
	}
	return f.Machine.String()
}

// readSmall reads the regular file at path when it is at most max bytes (stat first: never a
// FIFO, never more than max).
func readSmall(path string, max int64) ([]byte, error) {
	if fi, err := os.Stat(path); err != nil {
		return nil, err
	} else if !fi.Mode().IsRegular() { // (opening a FIFO waits for a writer)
		return nil, fmt.Errorf("%s isn't a regular file", path)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s isn't a regular file", path)
	}
	if fi.Size() > max {
		return nil, fmt.Errorf("%s is too big (%d bytes; at most %d)", path, fi.Size(), max)
	}
	return io.ReadAll(io.LimitReader(f, max+1))
}

// newer reports whether version a is newer than b (unordered versions: no).
func newer(a, b string) bool {
	c, ok := release.Compare(a, b)
	return ok && c > 0
}
