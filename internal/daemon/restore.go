package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/backup"
	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/osutil"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

const restoreUsage = `swbctl restore: bring a control plane back from a backup.

  swbctl restore [-data DIR] [-backup NAME|latest] [-force]
  swbctl restore -list
  swbctl restore -file backup.sbbk

Where the backups are, and the backup key, come from the environment or a file, never
from the command line (others on this computer can read that):

  SB_BACKUP_ENDPOINT    https://s3.eu-central-1.amazonaws.com (or R2, B2, MinIO…)
  SB_BACKUP_REGION      us-east-1 (auto for R2)
  SB_BACKUP_BUCKET      the bucket
  SB_BACKUP_PREFIX      the folder in it, if any
  SB_BACKUP_ACCESS_KEY  SB_BACKUP_SECRET_KEY
  SB_BACKUP_PATH_STYLE  1 for path-style addressing (MinIO, most self-hosted storage)
  SB_BACKUP_KEY         the backup key (sbk1-…)

or -config FILE, a JSON file with endpoint, region, bucket, prefix, access_key,
secret_key, path_style and key; and -key-file FILE for the key alone.

Backups made since the vault key left them don't carry the key that seals the stored
credentials (provider keys, tokens, secrets): -vault-key-file FILE gives it (the .sbvk
file from Settings → Security → Export vault key, or the sbvk1-… text itself), and the
restore checks it against the backup's. Without it, -discard-credentials blanks those
credentials (everything else is kept; the server makes a fresh key at its start).

The data directory must be empty or missing: with -force, what's there is moved aside to
DIR.before-restore-<time>, never deleted. Stop the server first (systemctl --user stop switchboard).

`

// Restore is `swbctl restore`, on the server's own computer.
func Restore(args []string) error {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprint(fs.Output(), restoreUsage); fs.PrintDefaults() }
	data := fs.String("data", dataDefault(), "data directory to restore into")
	force := fs.Bool("force", false, "restore over a data directory that isn't empty (it's moved aside)")
	list := fs.Bool("list", false, "list the backups and exit")
	name := fs.String("backup", "latest", "the backup to restore (a name from -list, or latest)")
	file := fs.String("file", "", "restore from this downloaded backup file instead of the storage")
	cfgFile := fs.String("config", "", "JSON file with the storage settings and key")
	keyFile := fs.String("key-file", "", "file holding the backup key")
	vaultFile := fs.String("vault-key-file", "", "file holding the backup's vault key (the .sbvk file, or the sbvk1-… text)")
	discardCreds := fs.Bool("discard-credentials", false, "restore without the vault key: the stored credentials (provider keys, tokens, secrets) are blanked")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usageErr("swbctl restore takes flags only (swbctl restore -h), not %q", fs.Arg(0))
	}

	cfg, keyText, err := restoreSettings(*cfgFile, *keyFile)
	if err != nil {
		return err
	}
	ctx := context.Background()
	if *list {
		cl, err := backup.NewClient(cfg)
		if err != nil {
			return err
		}
		objs, err := cl.List(ctx, cl.Config().Prefix)
		if err != nil {
			return err
		}
		ls := backup.Backups(objs, cl.Config().Prefix)
		if len(ls) == 0 {
			fmt.Fprintf(Stdout, "no backups in %s\n", cl.Config().Where())
		}
		for _, l := range ls {
			fmt.Fprintf(Stdout, "%s  %s  %8.1f MB  %s\n", l.Created.Local().Format("2006-01-02 15:04"), l.Name, float64(l.Size)/1e6, l.Build)
		}
		return nil
	}
	dir, err := filepath.Abs(*data)
	if err != nil {
		return err
	}
	unlock, err := core.LockDataDir(dir) // no server runs on it meanwhile
	if err != nil {
		return err
	}
	defer unlock()
	if ents, err := os.ReadDir(dir); err == nil && len(ents) > 0 && !*force {
		return fmt.Errorf("%s isn't empty: restore into a new data directory, or add -force to move it aside (to %s.before-restore-<time>) and restore in its place", dir, dir)
	}

	if keyText == "" {
		return errors.New("the backup key is needed: set SB_BACKUP_KEY, or use -key-file or -config")
	}
	key, err := backup.ParseKey(keyText)
	if err != nil {
		return err
	}
	var vault core.RestoreVault
	if *discardCreds {
		vault.Discard = true
	} else if *vaultFile != "" {
		b, err := os.ReadFile(*vaultFile)
		if err != nil {
			return err
		}
		if _, err := core.ParseVaultKeys(b); err != nil { // the file is a key, checked before the download
			return err
		}
		vault.Raw = b
	}

	var src io.Reader
	var size int64
	var what string
	start := time.Now()
	if *file != "" {
		f, err := os.Open(*file)
		if err != nil {
			return err
		}
		defer f.Close()
		fi, _ := f.Stat()
		src, size, what = f, fi.Size(), *file
	} else {
		cl, err := backup.NewClient(cfg)
		if err != nil {
			return err
		}
		if *name == "latest" {
			objs, err := cl.List(ctx, cl.Config().Prefix)
			if err != nil {
				return err
			}
			ls := backup.Backups(objs, cl.Config().Prefix)
			if len(ls) == 0 {
				return fmt.Errorf("no backups in %s", cl.Config().Where())
			}
			*name = ls[0].Name
		}
		body, n, err := cl.Get(ctx, cl.Config().Prefix+*name)
		if err != nil {
			return err
		}
		defer body.Close()
		src, size, what = body, n, *name
	}
	fmt.Fprintf(Stderr, "restoring %s (%.1f MB) into %s\n", what, float64(size)/1e6, dir)
	pr := &progressReader{r: src, total: size, last: time.Now()}
	meta, err := core.RestoreArchive(pr, key, dir, vault)
	pr.done()
	if err != nil {
		return err
	}
	aside, err := core.SwapRestored(dir)
	if err != nil {
		return err
	}
	fmt.Fprintf(Stdout, "restored a backup of %s from %s (Switchboard %s): %d projects, %d chats, in %s\n",
		orDash(meta.Hostname), meta.Created.Local().Format("2006-01-02 15:04"), meta.Build, meta.Projects, meta.Chats, time.Since(start).Round(100*time.Millisecond))
	if aside != "" {
		fmt.Fprintf(Stdout, "the data that was there is in %s (delete it when you're sure)\n", aside)
	}
	fmt.Fprint(Stdout, restoreNextSteps)
	if names := restoredMachineNames(dir); len(names) > 0 {
		fmt.Fprintf(Stdout, "\nMachines in this backup: %s\n", joinNames(names))
	}
	return nil
}

// restoredMachineNames lists the machines a restored data directory knows (their tokens are
// the ones from the backup; best effort — nil when the database can't be read read-only).
func restoredMachineNames(dir string) []string {
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "switchboard.db")+"?mode=ro&_pragma=busy_timeout(500)")
	if err != nil {
		return nil
	}
	defer db.Close()
	rows, err := db.Query(`SELECT name FROM machines WHERE token_hash != '' ORDER BY created`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil
		}
		out = append(out, n)
	}
	return out
}

// restoreNextSteps is what a restore prints after it: the paths in it are a machine's (its
// service user's), not the computer's that runs the restore.
const restoreNextSteps = `
Next:
  - start the server (systemctl --user restart switchboard; from a source checkout, make start)
  - the restored server has no paired devices: claim it again with the bootstrap secret it
    prints at its first start (kept in <data>/bootstrap-secret)
  - chats come back stopped; they start again from their branches when you message them
  - machines reconnect by themselves if this server has the old address. A machine that
    rotated its token after this backup was taken (they rotate about every 83 days) can't:
    the restored server doesn't know its new token, and it waits with "doesn't know this
    machine's token". Rotate it here (swbctl machine rotate <id>) and, on the machine, put
    the new token in SB_TOKEN in ~/.config/switchboard-machine/env (or
    $XDG_CONFIG_HOME/switchboard-machine/env) of the user its service runs as, or in the
    file its SB_TOKEN_FILE names: it picks it up within 5 minutes. Or re-enrol it
    (swbctl machine add). If the address changed, set SB_SERVER in that env file on each
    machine and restart switchboard-machine there
  - scheduled backups are paused: resume them in Settings → Backups
`

// joinNames lists machine names for the restore's output: up to five, then the rest counted.
func joinNames(names []string) string {
	const max = 5
	if len(names) <= max {
		return strings.Join(names, ", ")
	}
	return strings.Join(names[:max], ", ") + fmt.Sprintf(" and %d others", len(names)-max)
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// restoreSettings reads the storage settings and key from a file or the environment.
func restoreSettings(cfgFile, keyFile string) (backup.S3Config, string, error) {
	var c struct {
		backup.S3Config
		Key string `json:"key"`
	}
	if cfgFile != "" {
		b, err := os.ReadFile(cfgFile)
		if err != nil {
			return c.S3Config, "", err
		}
		if err := json.Unmarshal(b, &c); err != nil {
			return c.S3Config, "", fmt.Errorf("%s: %v", cfgFile, err)
		}
	}
	env := func(dst *string, name string) {
		if v := os.Getenv(name); v != "" {
			*dst = v
		}
	}
	env(&c.Endpoint, "SB_BACKUP_ENDPOINT")
	env(&c.Region, "SB_BACKUP_REGION")
	env(&c.Bucket, "SB_BACKUP_BUCKET")
	env(&c.Prefix, "SB_BACKUP_PREFIX")
	env(&c.AccessKey, "SB_BACKUP_ACCESS_KEY")
	env(&c.SecretKey, "SB_BACKUP_SECRET_KEY")
	env(&c.Key, "SB_BACKUP_KEY")
	if v := os.Getenv("SB_BACKUP_PATH_STYLE"); v == "1" || v == "true" {
		c.PathStyle = true
	}
	if keyFile != "" {
		b, err := os.ReadFile(keyFile)
		if err != nil {
			return c.S3Config, "", err
		}
		c.Key = strings.TrimSpace(string(b))
	}
	return c.S3Config, c.Key, nil
}

type progressReader struct {
	r     io.Reader
	n     int64
	total int64
	last  time.Time
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.n += int64(n)
	if time.Since(p.last) > time.Second {
		p.last = time.Now()
		if p.total > 0 {
			fmt.Fprintf(Stderr, "\r  %.1f of %.1f MB (%d%%)", float64(p.n)/1e6, float64(p.total)/1e6, p.n*100/p.total)
		} else {
			fmt.Fprintf(Stderr, "\r  %.1f MB", float64(p.n)/1e6)
		}
	}
	return n, err
}

func (p *progressReader) done() {
	fmt.Fprintf(Stderr, "\r  %.1f MB read%20s\n", float64(p.n)/1e6, "")
}

// BackupReset is `swbctl backup-reset`: it removes the backup settings and key
// (for a lost key), from the server itself, which is what proves it's the owner.
func BackupReset(args []string) error {
	fs := flag.NewFlagSet("backup-reset", flag.ContinueOnError)
	data := fs.String("data", dataDefault(), "data directory")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usageErr("swbctl backup-reset takes -data only, not %q", fs.Arg(0))
	}
	st, err := store.Open(filepath.Join(*data, "switchboard.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	if err := openVault(st, *data); err != nil {
		return err
	}
	if err := st.PutBackupConfig(nil); err != nil {
		return err
	}
	fmt.Fprintln(Stdout, "backups are off and their settings and key are gone (backups already stored stay where they are). Set them up again in Settings → Backups: you get a new key.")
	return nil
}

// dataDefault is the server's data directory: $XDG_DATA_HOME/switchboard
// (~/.local/share/switchboard).
func dataDefault() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(osutil.XDGDir(os.Getenv, "XDG_DATA_HOME", filepath.Join(home, ".local", "share")), "switchboard")
}
