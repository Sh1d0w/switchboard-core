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
	"path/filepath"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// `swbctl vault`: the server's vault key from the command line. Export downloads the .sbvk
// file (the keys in use and the ones rotations left behind) to keep offline; rotate re-seals
// everything under a new key. Both are Owner routes with a confirm (the approved design): by
// default the command raises a confirmation card and waits for another Owner device to approve
// it; --confirm carries a token or card id from elsewhere; --secret confirms with the
// bootstrap secret. A device never confirms its own change.

const vaultUsage = `usage: swbctl vault status                                   the vault key's metadata (no key texts)
       swbctl vault export --out FILE [--confirm C | --secret SBO-…]   the server's vault keys, to a file (0600) to keep offline
       swbctl vault rotate [--confirm C | --secret SBO-…]               a new key: everything re-sealed; export again after

  The confirm credential: by default the command raises a card and waits for another Owner
  device to approve it (Settings → Security); --confirm carries a confirm token or card id
  from elsewhere; --secret confirms with the bootstrap secret.`

// cardWaitLimit is how long a raised card is waited for (cards live 10 minutes).
const cardWaitLimit = 11 * time.Minute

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
	secret := fs.String("secret", "", "confirm with the bootstrap secret")
	confirm := fs.String("confirm", "", "a confirm token or card id from another Owner device (or this one's card)")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 || *out == "" {
		return usagef("usage: swbctl vault export --out FILE [--confirm C | --secret SBO-…]")
	}
	if *secret != "" {
		argvWarning("--secret") // the secret is on the command line: shell history and process list
	}
	body := []byte("{}")
	tok, err := vaultCredential(*confirm, *secret, "POST", "/api/v1/vault/export", body, "Export the server's vault key")
	if err != nil {
		return err
	}
	b, err := vaultCallConfirmed("POST", "/vault/export", body, tok, nil)
	if err != nil {
		return err
	}
	// check what we got before writing it: the file is the only copy of the keys a restore asks for
	keys, perr := core.ParseVaultKeys(b)
	if perr != nil {
		return fmt.Errorf("the server's export didn't read back as a vault key file: %w", perr)
	}
	if err := writeFile0600(*out, b); err != nil {
		return err
	}
	fmt.Fprintf(cmdOut, "Wrote %s (0600): the server's vault keys, %d of them.\n", *out, len(keys))
	fmt.Fprintln(cmdOut, "Keep it offline (a password manager), never on the backup destination: a restore asks for it, and it is as good as the server's keys.")
	return nil
}

func vaultRotate(args []string) error {
	fs := flag.NewFlagSet("vault rotate", flag.ContinueOnError)
	secret := fs.String("secret", "", "confirm with the bootstrap secret")
	confirm := fs.String("confirm", "", "a confirm token or card id from another Owner device (or this one's card)")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usagef("usage: swbctl vault rotate [--confirm C | --secret SBO-…]")
	}
	if *secret != "" {
		argvWarning("--secret") // the secret is on the command line: shell history and process list
	}
	body := []byte("{}")
	tok, err := vaultCredential(*confirm, *secret, "POST", "/api/v1/vault/rotate", body, "Rotate the server's vault key")
	if err != nil {
		return err
	}
	var r struct {
		OK    bool   `json:"ok"`
		KeyID string `json:"key_id"`
	}
	if _, err := vaultCallConfirmed("POST", "/vault/rotate", body, tok, &r); err != nil {
		return err
	}
	fmt.Fprintf(cmdOut, "Rotated: everything sealed is now under key %s. The old keys stay for the archives they open.\n", r.KeyID)
	fmt.Fprintln(cmdOut, "Export the new file now (swbctl vault export --out FILE) and keep it offline: a restore of a backup taken from now on asks for it.")
	return nil
}

// vaultCredential is the confirm credential for one confirmed request: --confirm as given,
// else one the bootstrap secret issues, else a card this computer raises and waits for
// another Owner device (or the bootstrap secret) to approve.
func vaultCredential(confirm, secret, method, path string, body []byte, purpose string) (string, error) {
	if confirm != "" {
		return confirm, nil
	}
	sum := sha256.Sum256(body)
	req := map[string]any{"purpose": purpose, "method": method, "path": path, "body_sha256": hex.EncodeToString(sum[:])}
	if secret != "" {
		req["secret"] = secret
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
	var r struct {
		ConfirmationID string `json:"confirmation_id"`
	}
	if err := call("POST", "/auth/confirmations", req, &r); err != nil {
		return "", err
	}
	if r.ConfirmationID == "" {
		return "", errors.New("the server raised no confirmation")
	}
	fmt.Fprintf(cmdOut, "Raised confirmation %s: approve it on another Owner device (Settings → Security), or run this again with --secret SBO-… to confirm with the bootstrap secret.\n", r.ConfirmationID)
	return r.ConfirmationID, nil
}

// vaultCallConfirmed posts a confirmed request and answers its bytes, retrying while the
// confirmation card waits for its answer (the card runs the request once, so the retry that
// finds it approved is the request itself).
func vaultCallConfirmed(method, path string, body []byte, tok string, out any) ([]byte, error) {
	deadline := time.Now().Add(cardWaitLimit)
	waited := false
	for {
		req, err := request(context.Background(), method, path, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Switchboard-Confirm", tok)
		resp, err := send(httpClient, req) // >= 300: an error with the server's words
		if err != nil {
			// send's words are the server's error field: a card still waiting for its answer
			if err.Error() == "confirm_pending" && time.Now().Before(deadline) {
				if !waited {
					fmt.Fprintln(cmdOut, "Waiting for another Owner device to approve…")
					waited = true
				}
				time.Sleep(2 * time.Second)
				continue
			}
			return nil, err
		}
		b, rerr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if rerr != nil {
			return nil, rerr
		}
		if out != nil && len(b) > 0 {
			if err := json.Unmarshal(b, out); err != nil {
				return nil, err
			}
		}
		return b, nil
	}
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// writeFile0600 writes owner-only even when the path already exists with a looser mode: a
// temp file in the same directory, chmod 0600, then rename over it (os.WriteFile's mode
// applies only on creation, and the export holds the server's keys).
func writeFile0600(path string, b []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}
