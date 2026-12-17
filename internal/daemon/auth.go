package daemon

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// AuthCmd is `swbctl auth bootstrap|recover|enforce|grace` — the server's own shell: it reads
// and changes the server's auth state directly in its data directory. A running server picks
// the mode up within seconds (it re-reads it), and the bootstrap secret's hash at once; the
// secret itself is written for the terminal to show, never the log.

const authShellUsage = `usage: swbctl auth bootstrap [-data DIR] [--rotate]   the server's bootstrap secret (or a new one: the old stops working)
       swbctl auth recover [-data DIR]                     a new bootstrap secret and every device revoked (all devices lost: claim again with it)
       swbctl auth enforce [-data DIR]                     end the grace now: unpaired requests are refused
       swbctl auth grace [-data DIR] [WHEN]                the grace banner's date (2006-01-02, or ms); none: 14 days out. Nothing is cut off at it
`

func AuthCmd(args []string) error {
	if len(args) == 0 {
		return usageErr("%s", authShellUsage)
	}
	switch args[0] {
	case "bootstrap":
		return authBootstrap(args)
	case "recover":
		return authRecover(args[1:])
	case "enforce":
		return authEnforce(args[1:])
	case "grace":
		return authGrace(args[1:])
	}
	return usageErr("swbctl auth takes bootstrap, recover, enforce or grace on the server's computer, not %q", args[0])
}

// authBootstrap prints the server's bootstrap secret (bootstrap), or mints a new one
// (--rotate, recover): the old stops working, the new one is shown here and kept in
// <data>/bootstrap-secret (0600).
func authBootstrap(args []string) error {
	fs := flag.NewFlagSet("auth "+args[0], flag.ContinueOnError)
	data := fs.String("data", dataDefault(), "data directory")
	rotate := fs.Bool("rotate", false, "mint a new secret (the old one stops working)")
	if err := parseFlags(fs, args[1:]); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usageErr("swbctl auth %s takes -data and --rotate only, not %q", args[0], fs.Arg(0))
	}
	st, err := store.Open(filepath.Join(*data, "switchboard.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	secretPath := filepath.Join(*data, "bootstrap-secret")
	if !*rotate {
		b, err := os.ReadFile(secretPath)
		if err == nil {
			fmt.Fprintf(Stdout, "The server's bootstrap secret (kept in %s, 0600):\n\n  %s\n\nIt claims a device and confirms requests while no Owner device is around.\n", secretPath, strings.TrimSpace(string(b)))
			return nil
		}
		if st.Setting(store.AuthBootstrapHashK) != "" {
			return fmt.Errorf("the secret's file (%s) is gone, but the secret still works: `swbctl auth bootstrap --rotate` mints a new one", secretPath)
		}
		// the server never ran with auth: mint it here, as its first start would
		*rotate = true
	}
	secret := core.NewBootstrapSecret()
	if err := core.WriteSecretFile(secretPath, secret); err != nil {
		return err
	}
	if err := st.SetSetting(store.AuthBootstrapHashK, core.HashToken(secret)); err != nil {
		return err
	}
	// the confirm tokens the old secret issued end with it (a fresh mint has none)
	if *rotate {
		if err := st.DeleteAuthConfirmTokens(""); err != nil {
			return err
		}
	}
	if err := st.SetSetting(store.AuthBootstrapKey, fmt.Sprintf("%d", time.Now().UnixMilli())); err != nil {
		return err
	}
	verb := "minted"
	if *rotate && args[0] == "bootstrap" {
		verb = "rotated"
	}
	st.LogAuthAudit("", "auth", "bootstrap", verb, "")
	fmt.Fprintf(Stdout, "Switchboard owner bootstrap secret:\n\n  %s\n\nPrinted once here, never written to the server log, and kept in %s (0600).\n", secret, secretPath)
	if *rotate {
		fmt.Fprintln(Stdout, "\nThe old secret stops working. Claim a device with this one (swbctl auth claim), or confirm a request with it.")
	} else {
		fmt.Fprintln(Stdout, "\nClaim the server's first device with it (swbctl auth claim) — the server also prints it at its first start.")
	}
	return nil
}

// authRecover is the way back when every device is lost: it mints a new bootstrap secret and
// revokes every device — the lost ones are still un-revoked Owners, and a claim is refused
// while one exists — so `swbctl auth claim` works again. Run it on the server's own computer:
// that is the trust root. Audited like any Owner action.
func authRecover(args []string) error {
	fs := flag.NewFlagSet("auth recover", flag.ContinueOnError)
	data := fs.String("data", dataDefault(), "data directory")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usageErr("swbctl auth recover takes -data only, not %q", fs.Arg(0))
	}
	st, err := store.Open(filepath.Join(*data, "switchboard.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	secret := core.NewBootstrapSecret()
	secretPath := filepath.Join(*data, "bootstrap-secret")
	if err := core.WriteSecretFile(secretPath, secret); err != nil {
		return err
	}
	if err := st.SetSetting(store.AuthBootstrapHashK, core.HashToken(secret)); err != nil {
		return err
	}
	// every device goes: its pairing codes end with it, and the confirmations alive on it
	// (cards it raised or approved) are denied; the confirm tokens go with the old secret
	n, err := st.RevokeAllDevices()
	if err != nil {
		return err
	}
	if err := st.SetSetting(store.AuthBootstrapKey, fmt.Sprintf("%d", time.Now().UnixMilli())); err != nil {
		return err
	}
	st.LogAuthAudit("", "auth", "recover", fmt.Sprintf("secret minted, %d devices revoked", n), "")
	fmt.Fprintf(Stdout, "Switchboard owner bootstrap secret:\n\n  %s\n\nPrinted once here, never written to the server log, and kept in %s (0600).\n", secret, secretPath)
	fmt.Fprintf(Stdout, "\n%d device(s) revoked (their pairing codes and live confirmations ended with them). Claim a device with this new secret: `swbctl auth claim`.\n", n)
	return nil
}

// authEnforce ends the grace now: the server refuses unpaired requests from its next check.
func authEnforce(args []string) error {
	fs := flag.NewFlagSet("auth enforce", flag.ContinueOnError)
	data := fs.String("data", dataDefault(), "data directory")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usageErr("swbctl auth enforce takes -data only, not %q", fs.Arg(0))
	}
	st, err := store.Open(filepath.Join(*data, "switchboard.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.SetSetting(store.AuthModeKey, core.AuthModeEnforced); err != nil {
		return err
	}
	st.LogAuthAudit("", "auth", "enforce", core.AuthModeEnforced, "")
	fmt.Fprintln(Stdout, "The server now enforces device auth: unpaired requests are refused (401 pair_required). Paired devices carry on.")
	return nil
}

// authGrace sets the grace banner's date (a date, or ms); if nothing is given, 14 days out (as
// at claim time). The server keeps serving unpaired clients, with a warning, until the operator
// ends the grace (`swbctl auth enforce`, or the Owner's route) — the date itself cuts nothing
// off, it is when the banner says the rollout was meant to be done.
func authGrace(args []string) error {
	fs := flag.NewFlagSet("auth grace", flag.ContinueOnError)
	data := fs.String("data", dataDefault(), "data directory")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return usageErr("swbctl auth grace takes -data and a date (or ms), not %q", fs.Args())
	}
	st, err := store.Open(filepath.Join(*data, "switchboard.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	when := ""
	if fs.NArg() == 1 {
		when = fs.Arg(0)
	}
	ms, err := parseGraceWhen(when, st.Setting(store.AuthGraceUntilKey))
	if err != nil {
		return err
	}
	if err := st.SetSetting(store.AuthModeKey, core.AuthModeGrace); err != nil {
		return err
	}
	if err := st.SetSetting(store.AuthGraceUntilKey, strconv.FormatInt(ms, 10)); err != nil {
		return err
	}
	st.LogAuthAudit("", "auth", "grace", time.UnixMilli(ms).UTC().Format(time.RFC3339), "")
	fmt.Fprintf(Stdout, "The grace banner's date is %s. Unpaired requests keep working, warned, until you end the grace: `swbctl auth enforce` (or the Owner's route) — the date itself cuts nothing off.\n", time.UnixMilli(ms).Format("2006-01-02 15:04"))
	return nil
}

// parseGraceWhen reads a grace end: a date (2006-01-02), ms, or — when none is given — the
// stored one, or 14 days out.
func parseGraceWhen(when, stored string) (int64, error) {
	if when == "" {
		if v, err := strconv.ParseInt(strings.TrimSpace(stored), 10, 64); err == nil && v > 0 {
			return v, nil
		}
		return time.Now().Add(14 * 24 * time.Hour).UnixMilli(), nil
	}
	if t, err := time.Parse("2006-01-02", when); err == nil {
		return t.UnixMilli(), nil
	}
	if v, err := strconv.ParseInt(strings.TrimSpace(when), 10, 64); err == nil && v > 0 {
		return v, nil
	}
	return 0, fmt.Errorf("%q is not a date (2006-01-02) or a time in ms", when)
}
