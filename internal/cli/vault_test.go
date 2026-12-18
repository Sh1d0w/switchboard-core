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
	if err := vaultEntry(context.Background(), nil, []string{"export", "--out", out, "--confirm", "sbd_test1"}); err != nil {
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
	if err := vaultEntry(context.Background(), nil, []string{"export", "--out", missing, "--confirm", "sbd_test1"}); err == nil {
		t.Fatal("writing into a missing directory succeeded")
	}
	if acked.Load() != 0 {
		t.Fatal("an export whose file wasn't written was acknowledged")
	}
	stale.Store(true)
	out := filepath.Join(t.TempDir(), "keys.sbvk")
	err := vaultEntry(context.Background(), nil, []string{"export", "--out", out, "--confirm", "sbd_test1"})
	if err == nil || !strings.Contains(err.Error(), "export again") || !strings.Contains(err.Error(), out) {
		t.Fatalf("a stale ack: %v, want an error naming the file and saying to export again", err)
	}
	if n := acked.Load(); n != 1 {
		t.Fatalf("acks: %d, want 1", n)
	}
}

// swbctl vault forget: --key (repeatable) or --all, never both or neither; the body the
// confirmation is bound to is the body sent; the warning comes before anything is asked.
func TestVaultForget(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	var confirms []string
	fakeServer(t, "1-2", `{}`, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v1/vault/retired-keys/forget":
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			bodies = append(bodies, string(b))
			confirms = append(confirms, r.Header.Get("X-Switchboard-Confirm"))
			mu.Unlock()
			fmt.Fprint(w, `{"ok":true,"forgotten":2,"retired_keys":[{"key_id":"cccc","created":3}]}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	out := captureOut(t)
	for _, bad := range [][]string{{"forget"}, {"forget", "--all", "--key", "aaaa"}, {"forget", "stray", "--all"}} {
		if err := vaultEntry(context.Background(), nil, bad); err == nil {
			t.Errorf("swbctl vault %v: no usage error", bad)
		}
	}
	if err := vaultEntry(context.Background(), nil, []string{"forget", "--key", "aaaa", "--key", "bbbb", "--confirm", "sbd_test1"}); err != nil {
		t.Fatal(err)
	}
	if err := vaultEntry(context.Background(), nil, []string{"forget", "--all", "--confirm", "sbd_test2"}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 || bodies[0] != `{"key_ids":["aaaa","bbbb"]}` || bodies[1] != `{"all":true}` {
		t.Fatalf("bodies sent: %q", bodies)
	}
	if confirms[0] != "sbd_test1" || confirms[1] != "sbd_test2" {
		t.Fatalf("confirm credentials sent: %q", confirms)
	}
	o := out.String()
	if !strings.Contains(o, "can't be restored any more") || !strings.Contains(o, "aaaa, bbbb") || !strings.Contains(o, "Forgot 2 retired keys; 1 left.") {
		t.Fatalf("output: %s", o)
	}
}

// swbctl vault status lists the retired keys by id and says when the last kept export is
// stale.
func TestVaultStatusRetiredKeys(t *testing.T) {
	fakeServer(t, "1-2", `{}`, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"key_id":"cur0","rotating":false,"exported_at":1765000000000,"exported_stale":true,"old_keys":2,`+
			`"retired_keys":[{"key_id":"old1","created":1764000000000},{"key_id":"old2","created":1764500000000}],"format":"sbvk1"}`)
	})
	out := captureOut(t)
	if err := vaultEntry(context.Background(), nil, []string{"status"}); err != nil {
		t.Fatal(err)
	}
	o := out.String()
	for _, want := range []string{"Vault key cur0", "retired old1", "retired old2", "swbctl vault forget", "rotated away since"} {
		if !strings.Contains(o, want) {
			t.Errorf("status lacks %q:\n%s", want, o)
		}
	}
}
