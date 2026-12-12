package chatdev

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"
)

// A minimal adb client (the device's adbd over TCP, inside the device's namespace): enough
// for the launcher to run shell commands (the boot check, the base device's setup, joining
// Wi-Fi, a clean shutdown). Google APIs images are userdebug with ro.adb.secure=0, so adbd
// asks no key; a device that asks for one (AUTH) is refused with an error.

const (
	aCNXN = 0x4e584e43
	aOPEN = 0x4e45504f
	aOKAY = 0x59414b4f
	aCLSE = 0x45534c43
	aWRTE = 0x45545257
	aAUTH = 0x48545541

	adbVersion = 0x01000001 // (skips the data checksum)
	adbMaxData = 256 << 10
)

// ErrADBAuth: the device asks for an adb key.
var ErrADBAuth = errors.New("the device asks for an adb key (ro.adb.secure is on)")

type adbMsg struct {
	cmd, arg0, arg1 uint32
	data            []byte
}

func writeADB(w io.Writer, m adbMsg) error {
	var h [24]byte
	binary.LittleEndian.PutUint32(h[0:], m.cmd)
	binary.LittleEndian.PutUint32(h[4:], m.arg0)
	binary.LittleEndian.PutUint32(h[8:], m.arg1)
	binary.LittleEndian.PutUint32(h[12:], uint32(len(m.data)))
	var sum uint32
	for _, b := range m.data {
		sum += uint32(b)
	}
	binary.LittleEndian.PutUint32(h[16:], sum)
	binary.LittleEndian.PutUint32(h[20:], m.cmd^0xffffffff)
	if _, err := w.Write(h[:]); err != nil {
		return err
	}
	_, err := w.Write(m.data)
	return err
}

func readADB(r io.Reader) (adbMsg, error) {
	var h [24]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return adbMsg{}, err
	}
	m := adbMsg{cmd: binary.LittleEndian.Uint32(h[0:]), arg0: binary.LittleEndian.Uint32(h[4:]), arg1: binary.LittleEndian.Uint32(h[8:])}
	if binary.LittleEndian.Uint32(h[20:]) != m.cmd^0xffffffff {
		return adbMsg{}, errors.New("adb: bad message")
	}
	n := binary.LittleEndian.Uint32(h[12:])
	if n > adbMaxData*4 {
		return adbMsg{}, fmt.Errorf("adb: a message of %d bytes", n)
	}
	m.data = make([]byte, n)
	_, err := io.ReadFull(r, m.data)
	return m, err
}

// adbShell runs cmd on the device at addr (its adbd, 127.0.0.1:5555) and returns what it
// printed. The context bounds the whole exchange.
func adbShell(ctx context.Context, addr, cmd string) (string, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return "", err
	}
	defer c.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(dl)
	} else {
		_ = c.SetDeadline(time.Now().Add(time.Minute))
	}
	stop := context.AfterFunc(ctx, func() { _ = c.SetDeadline(time.Now()) })
	defer stop()
	if err := writeADB(c, adbMsg{cmd: aCNXN, arg0: adbVersion, arg1: adbMaxData, data: []byte("host::\x00")}); err != nil {
		return "", err
	}
	for {
		m, err := readADB(c)
		if err != nil {
			return "", err
		}
		if m.cmd == aAUTH {
			return "", ErrADBAuth
		}
		if m.cmd == aCNXN {
			break
		}
	}
	const local = 1
	if err := writeADB(c, adbMsg{cmd: aOPEN, arg0: local, data: []byte("shell:" + cmd + "\x00")}); err != nil {
		return "", err
	}
	var out bytes.Buffer
	var remote uint32
	for {
		m, err := readADB(c)
		if err != nil {
			if errors.Is(err, io.EOF) && remote != 0 {
				return out.String(), nil
			}
			return out.String(), err
		}
		switch m.cmd {
		case aOKAY:
			remote = m.arg0
		case aWRTE:
			if out.Len() < 4<<20 {
				out.Write(m.data)
			}
			if err := writeADB(c, adbMsg{cmd: aOKAY, arg0: local, arg1: m.arg0}); err != nil {
				return out.String(), err
			}
		case aCLSE:
			if remote == 0 {
				return "", fmt.Errorf("adb: the device refused %q", strings.Fields(cmd)[0])
			}
			_ = writeADB(c, adbMsg{cmd: aCLSE, arg0: local, arg1: m.arg0})
			return out.String(), nil
		}
	}
}
