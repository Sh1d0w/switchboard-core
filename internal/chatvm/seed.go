package chatvm

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

// The seed disk: what the host hands a guest at each boot, as a raw read-only disk
// (serial sbseed): a 4096-byte header, then swbctl itself (the guest agent: sb-guest-start in
// images/vm runs it from there), padded to a whole sector. The header's first line is
// "SBSEED1 <program length> <program sha256>", its second the guest's settings (Seed). The
// token is never on the kernel's command line, which every process in the guest can read.

const (
	seedMagic  = "SBSEED1"
	seedHeader = 4096
)

// Seed is a guest's settings.
// MirrorAddr is where the registry cache is in the guest (images/vm/hosts.toml): a port
// nobody publishes, on loopback (the daemon's NO_PROXY).
const MirrorAddr = "127.0.0.1:31998"

type Seed struct {
	Token      string `json:"token"`       // asked of every connection to the guest agent
	Work       string `json:"work"`        // where the chat's workspace is mounted (the chat's own path: binds of it work)
	EgressPort uint32 `json:"egress_port"` // the host's vsock port for the egress proxy
	AgentPort  uint32 `json:"agent_port"`  // the guest agent's vsock port
	MirrorPort uint32 `json:"mirror_port"` // the host's vsock port for the registry cache (0: none)
}

var exeSum struct {
	sync.Mutex
	path, sum string
	size      int64
	mtime     int64
}

// programSum is the sha256 of the program at path (cached while its size and time stay).
func programSum(path string) (string, int64, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", 0, err
	}
	exeSum.Lock()
	defer exeSum.Unlock()
	if exeSum.path == path && exeSum.size == fi.Size() && exeSum.mtime == fi.ModTime().UnixNano() {
		return exeSum.sum, exeSum.size, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	exeSum.path, exeSum.sum, exeSum.size, exeSum.mtime = path, hex.EncodeToString(h.Sum(nil)), n, fi.ModTime().UnixNano()
	return exeSum.sum, n, nil
}

// WriteSeed writes a guest's seed disk at path (mode 0600): the header, then the program.
func WriteSeed(path, program string, s Seed) error {
	sum, size, err := programSum(program)
	if err != nil {
		return err
	}
	settings, err := json.Marshal(s)
	if err != nil {
		return err
	}
	head := fmt.Sprintf("%s %d %s\n%s\n", seedMagic, size, sum, settings)
	if len(head) > seedHeader {
		return errors.New("the seed's settings are too long")
	}
	src, err := os.Open(program)
	if err != nil {
		return err
	}
	defer src.Close()
	tmp := path + ".new"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(tmp)
		}
	}()
	if _, err := f.Write(append([]byte(head), make([]byte, seedHeader-len(head))...)); err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(src, size))
	if err != nil {
		return err
	}
	if n != size {
		return errors.New("the program changed while the seed was written")
	}
	if pad := (512 - (seedHeader+size)%512) % 512; pad > 0 {
		if _, err := f.Write(make([]byte, pad)); err != nil {
			return err
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	ok = true
	return os.Rename(tmp, path)
}

// ReadSeed reads a seed's settings (in the guest: from its seed disk).
func ReadSeed(path string) (Seed, error) {
	var s Seed
	f, err := os.Open(path)
	if err != nil {
		return s, err
	}
	defer f.Close()
	head := make([]byte, seedHeader)
	if _, err := io.ReadFull(f, head); err != nil {
		return s, err
	}
	r := bufio.NewReader(bytes.NewReader(head))
	first, _ := r.ReadString('\n')
	fields := strings.Fields(first)
	if len(fields) != 3 || fields[0] != seedMagic {
		return s, errors.New("not a seed disk")
	}
	if _, err := strconv.ParseInt(fields[1], 10, 64); err != nil {
		return s, errors.New("not a seed disk")
	}
	line, _ := r.ReadString('\n')
	if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &s); err != nil {
		return s, fmt.Errorf("the seed's settings: %v", err)
	}
	if len(s.Token) < 32 || s.AgentPort == 0 || !strings.HasPrefix(s.Work, "/") { // (EgressPort 0: no way out)
		return s, errors.New("the seed's settings are incomplete")
	}
	return s, nil
}
