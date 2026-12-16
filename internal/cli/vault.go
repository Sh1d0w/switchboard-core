package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// `swbctl vault`: the server's vault key from the command line. Export downloads the .sbvk
// file (the keys in use and the ones rotations left behind) to keep offline; rotate re-seals
// everything under a new key. Both are Owner routes with a confirm: this computer's device
// token confirms for itself, or the bootstrap secret (--secret) when no Owner device is around.

const vaultUsage = `usage: swbctl vault status                                  the vault key's metadata (no key texts)
       swbctl vault export --out FILE [--secret SBO-…]     the server's vault keys, to a file (0600) to keep offline
       swbctl vault rotate [--secret SBO-…]                a new key: everything re-sealed; export again after`

func vaultEntry(_ context.Context, _ *Env, args []string) error {
	if len(args) == 0 {
		return usagef("%s", vaultUsage)
	}
	switch args[0] {
	case "status":
		pos, herr := parse(flag.NewFlagSet("vault status", flag.ContinueOnError), args[1:])
		if herr != nil {
			return herr // -h: the usage; an unknown flag: the usage error
		}
		if len(pos) > 0 {
			return usagef("usage: swbctl vault status")
		}
		var st struct {
			KeyID      string `json:"key_id"`
			Rotating   bool   `json:"rotating"`
			ExportedAt int64  `json:"exported_at"`
			OldKeys    int    `json:"old_keys"`
			Format     string `json:"format"`
		}
		if err := call("GET", "/vault", nil, &st); err != nil {
			return err
		}
		fmt.Fprintf(cmdOut, "Vault key %s (%s), %d older key%s kept for the archives they open.\n", st.KeyID, st.Format, st.OldKeys, plural(st.OldKeys))
		if st.Rotating {
			fmt.Fprintln(cmdOut, "A rotation is under way; wait for it to finish.")
		}
		if st.ExportedAt > 0 {
			fmt.Fprintf(cmdOut, "Last exported %s.\n", time.UnixMilli(st.ExportedAt).Format("2006-01-02 15:04"))
		} else {
			fmt.Fprintln(cmdOut, "Never exported: a restore needs the key. Export it (swbctl vault export --out FILE) and keep the file offline.")
		}
		return nil
	case "export":
		return vaultExport(args[1:])
	case "rotate":
		return vaultRotate(args[1:])
	}
	return usagef("%s", vaultUsage)
}

func vaultExport(args []string) error {
	fs := flag.NewFlagSet("vault export", flag.ContinueOnError)
	out := fs.String("out", "", "file to write the .sbvk export to (0600; it holds the server's keys)")
	secret := fs.String("secret", "", "the bootstrap secret, when no Owner device is paired here")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 || *out == "" {
		return usagef("usage: swbctl vault export --out FILE [--secret SBO-…]")
	}
	body := []byte("{}")
	tok, err := vaultConfirm("POST", "/api/v1/vault/export", body, "Export the server's vault key", *secret)
	if err != nil {
		return err
	}
	b, err := vaultCall("POST", "/api/v1/vault/export", body, tok)
	if err != nil {
		return err
	}
	// check what we got before writing it: the file is the only copy of the keys a restore asks for
	keys, perr := core.ParseVaultKeys(b)
	if perr != nil {
		return fmt.Errorf("the server's export didn't read back as a vault key file: %w", perr)
	}
	if err := os.WriteFile(*out, b, 0o600); err != nil {
		return err
	}
	fmt.Fprintf(cmdOut, "Wrote %s (0600): the server's vault keys, %d of them.\n", *out, len(keys))
	fmt.Fprintln(cmdOut, "Keep it offline (a password manager), never on the backup destination: a restore asks for it, and it is as good as the server's keys.")
	return nil
}

func vaultRotate(args []string) error {
	fs := flag.NewFlagSet("vault rotate", flag.ContinueOnError)
	secret := fs.String("secret", "", "the bootstrap secret, when no Owner device is paired here")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usagef("usage: swbctl vault rotate [--secret SBO-…]")
	}
	body := []byte("{}")
	tok, err := vaultConfirm("POST", "/api/v1/vault/rotate", body, "Rotate the server's vault key", *secret)
	if err != nil {
		return err
	}
	var r struct {
		OK    bool   `json:"ok"`
		KeyID string `json:"key_id"`
	}
	if _, err := vaultCallRaw("POST", "/api/v1/vault/rotate", body, tok, &r); err != nil {
		return err
	}
	fmt.Fprintf(cmdOut, "Rotated: everything sealed is now under key %s. The old keys stay for the archives they open.\n", r.KeyID)
	fmt.Fprintln(cmdOut, "Export the new file now (swbctl vault export --out FILE) and keep it offline: a restore of a backup taken from now on asks for it.")
	return nil
}

// vaultConfirm gets a confirm token for one request (bound to its method, path and body):
// this computer's Owner device confirms for itself, or the bootstrap secret when none is paired.
func vaultConfirm(method, path string, body []byte, purpose, secret string) (string, error) {
	sum := sha256.Sum256(body)
	req := map[string]any{"purpose": purpose, "method": method, "path": path, "body_sha256": hex.EncodeToString(sum[:])}
	if secret != "" {
		req["secret"] = secret
	}
	var r struct {
		Token string `json:"token"`
	}
	if err := call("POST", "/auth/confirm", req, &r); err != nil {
		return "", err
	}
	if r.Token == "" {
		return "", errors.New("the server issued no confirm token")
	}
	return r.Token, nil
}

// vaultCall posts a confirmed request and answers its bytes (the export's .sbvk file).
func vaultCall(method, path string, body []byte, tok string) ([]byte, error) {
	b, err := vaultCallRaw(method, path, body, tok, nil)
	return b, err
}

func vaultCallRaw(method, path string, body []byte, tok string, out any) ([]byte, error) {
	req, err := request(context.Background(), method, path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Switchboard-Confirm", tok)
	resp, err := send(httpClient, req) // >= 300: an error with the server's words
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if out != nil && len(b) > 0 {
		if err := json.Unmarshal(b, out); err != nil {
			return nil, err
		}
	}
	return b, nil
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
