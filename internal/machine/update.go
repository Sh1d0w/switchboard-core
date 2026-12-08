package machine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// update replaces this binary with the control plane's (they must match) and restarts.
func (a *Agent) update(ctx context.Context) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exe, _ = filepath.EvalSymlinks(exe)
	req, err := http.NewRequestWithContext(ctx, "GET", a.Server+"/machine/v1/binary", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.Token)
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("downloading the control plane's version: HTTP %d", resp.StatusCode)
	}
	tmp := exe + ".new"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return fmt.Errorf("can't update %s: %v", exe, err)
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, h), resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && bytes.Equal(h.Sum(nil), fileHash(exe)) {
		// the control plane serves this very binary, yet says the versions differ
		err = fmt.Errorf("the control plane's binary is this one; restart the control plane")
	}
	if err == nil { // it must run here before it replaces this one
		vctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		if out, verr := exec.CommandContext(vctx, tmp, "version").Output(); verr != nil {
			err = fmt.Errorf("the control plane's binary doesn't run here: %v", verr)
		} else {
			log.Printf("updating to %s", strings.TrimSpace(string(out)))
		}
		cancel()
	}
	if err == nil {
		err = os.Rename(tmp, exe)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	log.Printf("updated to the control plane's version; restarting")
	return syscall.Exec(exe, os.Args, os.Environ())
}

func fileHash(path string) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil
	}
	return h.Sum(nil)
}
