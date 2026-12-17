package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/api"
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
       swbctl vault forget --key ID [--key ID…] | --all [--confirm C | --secret SBO-…]
                                                                         forget retired keys: archives sealed under them can't be restored any more

  The confirm credential: by default the command raises a card and waits for another Owner
  device to approve it (Settings → Security); --confirm carries a confirm token or card id
  from elsewhere; --secret confirms with the bootstrap secret.`

// cardWaitLimit is how long a raised card is waited for (cards live 10 minutes).
const cardWaitLimit = 11 * time.Minute

// confirmRetryDelay is the gap between polls while a raised card waits for its answer (tests
// shrink it; the server's card lives 10 minutes, so a fast poll costs nothing).
var confirmRetryDelay = 2 * time.Second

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
			KeyID         string `json:"key_id"`
			Rotating      bool   `json:"rotating"`
			ExportedAt    int64  `json:"exported_at"`
			ExportedStale bool   `json:"exported_stale"`
			OldKeys       int    `json:"old_keys"`
			RetiredKeys   []struct {
				KeyID   string `json:"key_id"`
				Created int64  `json:"created"`
			} `json:"retired_keys"`
			Format string `json:"format"`
		}
		if err := call("GET", "/vault", nil, &st); err != nil {
			return err
		}
		fmt.Fprintf(cmdOut, "Vault key %s (%s), %d older key%s kept for the archives they open.\n", st.KeyID, st.Format, st.OldKeys, plural(st.OldKeys))
		for _, k := range st.RetiredKeys {
			fmt.Fprintf(cmdOut, "  retired %s (kept since %s)\n", k.KeyID, time.UnixMilli(k.Created).Format("2006-01-02 15:04"))
		}
		if len(st.RetiredKeys) > 0 {
			fmt.Fprintln(cmdOut, "  (swbctl vault forget --key ID | --all: forget retired keys whose archives you no longer need)")
		}
		if st.Rotating {
			fmt.Fprintln(cmdOut, "A rotation is under way; wait for it to finish.")
		}
		// exported_at counts an export the client wrote to disk and acknowledged, not one
		// merely downloaded
		switch {
		case st.ExportedAt > 0 && st.ExportedStale:
			fmt.Fprintf(cmdOut, "Last export kept %s, under a key rotated away since: it can't restore backups taken after the rotation. Export again (swbctl vault export --out FILE).\n", time.UnixMilli(st.ExportedAt).Format("2006-01-02 15:04"))
		case st.ExportedAt > 0:
			fmt.Fprintf(cmdOut, "Last export kept %s (written to disk and acknowledged).\n", time.UnixMilli(st.ExportedAt).Format("2006-01-02 15:04"))
		default:
			fmt.Fprintln(cmdOut, "No export kept yet: a restore needs the key. Export it (swbctl vault export --out FILE) and keep the file offline.")
		}
		return nil
	case "export":
		return vaultExport(args[1:])
	case "rotate":
		return vaultRotate(args[1:])
	case "forget":
		return vaultForget(args[1:])
	}
	return usagef("%s", vaultUsage)
}

func vaultExport(args []string) error {
	fs := flag.NewFlagSet("vault export", flag.ContinueOnError)
	out := fs.String("out", "", "file to write the .sbvk export to (0600; it holds the server's keys)")
	secret := fs.String("secret", "", "confirm with the bootstrap secret")
	confirm := fs.String("confirm", "", "a confirm token or card id from another Owner device (or this one's card)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 || *out == "" {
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
	var vf core.VaultFile // (its key id and created time: what the acknowledgement names)
	if json.Unmarshal(b, &vf) != nil || vf.KeyID == "" || vf.Created <= 0 {
		return errors.New("the server's export names no key id or time: nothing was written")
	}
	if err := writeFile0600(*out, b); err != nil {
		return err
	}
	fmt.Fprintf(cmdOut, "Wrote %s (0600): the server's vault keys, %d of them.\n", *out, len(keys))
	// the file is on disk, synced: only now does the export count on the server
	if err := vaultExportAck(vf); err != nil {
		return fmt.Errorf("%s is written, but %w", *out, err)
	}
	fmt.Fprintln(cmdOut, "Keep it offline (a password manager), never on the backup destination: a restore asks for it, and it is as good as the server's keys.")
	return nil
}

// vaultExportAck tells the server the export's file is kept (written and synced): the export
// then counts (exported_at). An older server, which doesn't know the acknowledgement, counted
// the export when it prepared it.
func vaultExportAck(vf core.VaultFile) error {
	err := call("POST", "/vault/export/ack", map[string]any{"key_id": vf.KeyID, "created": vf.Created}, nil)
	switch {
	case err == nil:
		return nil
	case err.Error() == "export_stale":
		return errors.New("the server's vault key changed since this export was prepared (a rotation), so it can't restore backups taken from now on: export again")
	case err.Error() == "not found":
		return nil // (an older server: no acknowledgement to send)
	}
	return fmt.Errorf("the server didn't record the export (%v): export again, so the server knows the key is kept", err)
}

func vaultRotate(args []string) error {
	fs := flag.NewFlagSet("vault rotate", flag.ContinueOnError)
	secret := fs.String("secret", "", "confirm with the bootstrap secret")
	confirm := fs.String("confirm", "", "a confirm token or card id from another Owner device (or this one's card)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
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

func vaultForget(args []string) error {
	fs := flag.NewFlagSet("vault forget", flag.ContinueOnError)
	var keys multi
	fs.Var(&keys, "key", "a retired key's id to forget (repeat for more; swbctl vault status lists them)")
	all := fs.Bool("all", false, "forget every retired key")
	secret := fs.String("secret", "", "confirm with the bootstrap secret")
	confirm := fs.String("confirm", "", "a confirm token or card id from another Owner device (or this one's card)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 || (len(keys) > 0) == *all {
		return usagef("usage: swbctl vault forget --key ID [--key ID…] | --all [--confirm C | --secret SBO-…]")
	}
	if *secret != "" {
		argvWarning("--secret") // the secret is on the command line: shell history and process list
	}
	// the bytes hashed for the confirmation are the bytes sent
	req := map[string]any{"all": true}
	what := "every retired vault key"
	if !*all {
		req = map[string]any{"key_ids": []string(keys)}
		what = "the retired vault key" + plural(len(keys)) + " " + strings.Join(keys, ", ")
	}
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	fmt.Fprintf(cmdOut, "Forgetting %s. Warning: a backup sealed under a forgotten key can't be restored any more, unless you kept an earlier .sbvk export that holds it.\n", what)
	tok, err := vaultCredential(*confirm, *secret, "POST", "/api/v1/vault/retired-keys/forget", body, "Forget "+what)
	if err != nil {
		return err
	}
	var r struct {
		OK          bool `json:"ok"`
		Forgotten   int  `json:"forgotten"`
		RetiredKeys []struct {
			KeyID string `json:"key_id"`
		} `json:"retired_keys"`
	}
	if _, err := vaultCallConfirmed("POST", "/vault/retired-keys/forget", body, tok, &r); err != nil {
		return err
	}
	fmt.Fprintf(cmdOut, "Forgot %d retired key%s; %d left.\n", r.Forgotten, plural(r.Forgotten), len(r.RetiredKeys))
	fmt.Fprintln(cmdOut, "An .sbvk file exported before still holds them: replace it with a fresh export (swbctl vault export --out FILE) if they must be gone.")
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
	return issueConfirm(secret, method, api.CanonicalTarget(path), hex.EncodeToString(sum[:]), purpose,
		"or run this again with --secret SBO-… to confirm with the bootstrap secret.")
}

// vaultCallConfirmed posts a confirmed request and answers its bytes, waiting while the
// confirmation card waits for its answer (polled on GET /auth/confirmations/{id}) and sending
// the request once it is approved (the card runs it once).
func vaultCallConfirmed(method, path string, body []byte, tok string, out any) ([]byte, error) {
	b, err := sendConfirmed(context.Background(), method, path, body, tok, "")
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

// writeFile0600 writes owner-only even when the path already exists with a looser mode: a
// temp file in the same directory, chmod 0600, synced, then renamed over it and the directory
// synced (os.WriteFile's mode applies only on creation, and the export holds the server's
// keys: it must be on disk before the server is told it is kept).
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
	if err := tmp.Sync(); err != nil { // the bytes on disk before the name points at them
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	// the rename itself, durable: what the caller reports as kept must survive a power cut
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
