package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// fakeVaultFile is an export as the server makes it: one key, its id, its created time.
func fakeVaultFile(t *testing.T) (core.VaultFile, []byte) {
	t.Helper()
	k := make([]byte, 32)
	for i := range k {
		k[i] = byte(i)
	}
	f := core.VaultFile{Format: core.VaultFormat, Instance: "inst", KeyID: core.VaultKeyID(k), Created: 1765000000123,
		Keys: []core.VaultKeyEntry{{KeyID: core.VaultKeyID(k), Key: core.VaultKeyText(k), Created: 1765000000123}}}
	b, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	return f, b
}

func captureOut(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	old := cmdOut
	cmdOut = &out
	t.Cleanup(func() { cmdOut = old })
	return &out
}

// swbctl vault export acknowledges the export only once the file is on disk with the exact
// bytes the server sent, naming the file's key_id and created.
func TestVaultExportAcksAfterWrite(t *testing.T) {
	f, body := fakeVaultFile(t)
	out := filepath.Join(t.TempDir(), "keys.sbvk")
	var mu sync.Mutex
	var acks []map[string]any
	fakeServer(t, "1-2", `{}`, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v1/vault/export":
			w.Write(body)
		case "POST /api/v1/vault/export/ack":
			b, _ := io.ReadAll(r.Body)
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			// the file must already be there, whole, when the server hears it's kept
			if got, err := os.ReadFile(out); err != nil || !bytes.Equal(got, body) {
				t.Errorf("acknowledged before the file was written: %v", err)
			}
			mu.Lock()
			acks = append(acks, m)
			mu.Unlock()
			fmt.Fprintf(w, `{"key_id":%q,"exported_at":5,"exported_stale":false,"old_keys":0,"retired_keys":[],"format":"sbvk1"}`, f.KeyID)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	captureOut(t)
	if err := vaultEntry(context.Background(), nil, []string{"export", "--out", out, "--confirm", "cf1"}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(acks) != 1 || acks[0]["key_id"] != f.KeyID || acks[0]["created"] != float64(f.Created) {
		t.Fatalf("acks %v, want one naming %s %d", acks, f.KeyID, f.Created)
	}
	if st, err := os.Stat(out); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("the file: %v %v", st, err)
	}
}

// A file that can't be written is never acknowledged; an ack the server refuses as stale is
// an error that says to export again.
func TestVaultExportAckRefusals(t *testing.T) {
	_, body := fakeVaultFile(t)
	var stale atomic.Bool
	var acked atomic.Int32
	fakeServer(t, "1-2", `{}`, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/vault/export":
			w.Write(body)
		case "/api/v1/vault/export/ack":
			acked.Add(1)
			if stale.Load() {
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"error":"export_stale","detail":"rotated since"}`)
				return
			}
			fmt.Fprint(w, `{}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	captureOut(t)
	missing := filepath.Join(t.TempDir(), "no-such-dir", "keys.sbvk")
	if err := vaultEntry(context.Background(), nil, []string{"export", "--out", missing, "--confirm", "cf1"}); err == nil {
		t.Fatal("writing into a missing directory succeeded")
	}
	if acked.Load() != 0 {
		t.Fatal("an export whose file wasn't written was acknowledged")
	}
	stale.Store(true)
	out := filepath.Join(t.TempDir(), "keys.sbvk")
	err := vaultEntry(context.Background(), nil, []string{"export", "--out", out, "--confirm", "cf1"})
	if err == nil || !strings.Contains(err.Error(), "export again") || !strings.Contains(err.Error(), out) {
		t.Fatalf("a stale ack: %v, want an error naming the file and saying to export again", err)
	}
	if n := acked.Load(); n != 1 {
		t.Fatalf("acks: %d, want 1", n)
	}
}
