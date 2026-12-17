package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/daemon"
)

// `swbctl auth`: the server's device auth from the command line. Claiming a new server and
// pairing with a code keep this computer's token (SWB_DEVICE_TOKEN, else the token file keyed
// by the server, which every request to it carries); the Owner's device management works
// through the API; and the server's own shell verbs — bootstrap, recover, enforce, grace — run
// on the server's computer (internal/daemon: they read and change the server's state directly,
// without the server).

const authUsage = `usage: swbctl auth claim [--secret-file F | --secret-stdin] [--name N]   claim a new server (the bootstrap secret)
       swbctl auth pair --code XXXX-XXXX [--name N]                       pair with a code from the server's screen
       swbctl auth code [--scope device|owner] [--caps approve] [--minutes N] [--confirm TOKEN]
                                                                          a pairing code for a new device (Owner;
                                                                                                    an Owner-scope code: a confirmation, raised and waited for)
       swbctl auth devices | revoke <device-id> [--confirm TOKEN]          the server's devices; revoke one
                                                                                                    (an Owner device: a confirmation, raised and waited for)
       swbctl auth confirmations | answer <id> --approve|--deny           the confirmations waiting; answer one (another Owner device)
       swbctl auth confirm --purpose P --method M --path /api/v1/… [--body-file F | --body B]
                                                                          a confirm token for a request (scripts: Owner device or --secret)
       swbctl auth token                                                  this computer's device token (for scripts)
       swbctl auth bootstrap [--rotate] | recover | enforce | grace [WHEN]
                                                                          on the server's computer: the bootstrap secret,
                                                                          a new one (every device revoked), end the grace, the grace banner's date`

func authEntry(_ context.Context, _ *Env, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "bootstrap", "recover", "enforce", "grace":
			return daemon.AuthCmd(args) // on the server's computer
		}
	}
	return authCmd(args)
}

func authCmd(args []string) error {
	if err := flaglessSub("auth", &args, "devices", "token", "confirmations", "recover", "enforce"); err != nil {
		return err
	}
	if len(args) == 0 {
		return usagef("%s", authUsage)
	}
	switch args[0] {
	case "claim":
		return authClaim(args[1:])
	case "pair":
		return authPair(args[1:])
	case "code":
		return authCode(args[1:])
	case "revoke":
		fs := flag.NewFlagSet("auth revoke", flag.ContinueOnError)
		confirmTok := fs.String("confirm", "", "a confirm token (sbd_…) or confirmation id (cf_…) another Owner device gave, for an Owner device")
		pos, err := parse(fs, args[1:])
		if err != nil {
			return err
		}
		if err := need(pos, 1, "auth revoke <device-id> [--confirm TOKEN]"); err != nil {
			return err
		}
		return authRevoke(pos[0], *confirmTok)
	case "answer":
		fs := flag.NewFlagSet("auth answer", flag.ContinueOnError)
		approve := fs.Bool("approve", false, "approve it")
		deny := fs.Bool("deny", false, "deny it")
		pos, err := parse(fs, args[1:])
		if err != nil {
			return err
		}
		if err := need(pos, 1, "auth answer <confirmation-id> --approve|--deny"); err != nil {
			return err
		}
		if *approve == *deny {
			return usagef("say --approve or --deny")
		}
		if err := call("POST", "/auth/confirmations/"+pos[0]+"/answer", map[string]any{"approve": *approve}, nil); err != nil {
			return err
		}
		if *approve {
			fmt.Fprintln(cmdOut, "approved")
		} else {
			fmt.Fprintln(cmdOut, "denied")
		}
		return nil
	case "confirm":
		return authConfirm(args[1:])
	case "devices":
		var ds []map[string]any
		if err := call("GET", "/auth/devices", nil, &ds); err != nil {
			return err
		}
		idW := colWidth(14, ds, func(d map[string]any) any { return d["id"] })
		nameW := colWidth(20, ds, func(d map[string]any) any { return d["name"] })
		for _, d := range ds {
			state := "active"
			if rv := d["revoked_at"]; rv != nil && fmt.Sprint(rv) != "0" {
				state = "revoked"
			}
			caps := ""
			if cs, ok := d["caps"].([]any); ok && len(cs) > 0 {
				parts := make([]string, 0, len(cs))
				for _, c := range cs {
					parts = append(parts, fmt.Sprint(c))
				}
				caps = "  " + strings.Join(parts, ",")
			}
			fmt.Fprintf(cmdOut, "%-*v %-*v %-8v %-7v %v%v\n", idW, d["id"], nameW, d["name"], state, d["scope"], d["kind"], caps)
		}
		if len(ds) == 0 {
			fmt.Fprintln(cmdOut, "no devices")
		}
		return nil
	case "confirmations":
		var cs []map[string]any
		if err := call("GET", "/auth/confirmations", nil, &cs); err != nil {
			return err
		}
		for _, c := range cs {
			status := "waiting"
			if st := fmt.Sprint(c["status"]); st != "" && st != "pending" {
				status = st
			}
			fmt.Fprintf(cmdOut, "%v  %-8v %v %v %v\n", c["id"], status, c["method"], c["path"], c["purpose"])
		}
		if len(cs) == 0 {
			fmt.Fprintln(cmdOut, "no confirmations")
		}
		return nil
	case "token":
		tok := deviceToken()
		if tok == "" {
			return fmt.Errorf("this computer has no device token: claim the server (swbctl auth claim) or pair (swbctl auth pair --code …)")
		}
		fmt.Fprintln(cmdOut, tok)
		return nil
	}
	return usagef("%s", authUsage)
}

// authClaim makes this computer the server's first Owner device with the bootstrap secret (the
// server prints it at its first start, and keeps it in <data>/bootstrap-secret).
func authClaim(args []string) error {
	fs := flag.NewFlagSet("auth claim", flag.ContinueOnError)
	secret := fs.String("secret", "", "the bootstrap secret (SBO-…)")
	secretFile := fs.String("secret-file", "", "file holding the bootstrap secret")
	secretStdin := fs.Bool("secret-stdin", false, "read the secret from stdin (asked without echo on a terminal)")
	name := fs.String("name", "", "this computer's name in the server's device list")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if err := need(pos, 0, "auth claim [flags]"); err != nil {
		return err
	}
	given := *secret
	if given != "" {
		if *secretStdin {
			return usagef("give --secret or --secret-stdin, not both")
		}
		argvWarning("--secret") // the warning is for the flag's value, not one read from a file
	}
	if *secretFile != "" {
		if given != "" {
			return usagef("give --secret or --secret-file, not both")
		}
		b, err := os.ReadFile(*secretFile)
		if err != nil {
			return err
		}
		given = strings.TrimSpace(string(b))
	}
	var sec string
	var asked bool
	if given != "" {
		sec, asked = given, true
	} else {
		sec, asked, err = secretArg("--secret", "", *secretStdin, "Bootstrap secret: ")
		if err != nil {
			return err
		}
	}
	if !asked || sec == "" {
		return usagef("no secret: pass --secret, --secret-file or --secret-stdin (the server prints it at its first start)")
	}
	var r struct {
		Device map[string]any `json:"device"`
		Token  string         `json:"token"`
	}
	if err := call("POST", "/auth/claim", map[string]any{"secret": sec, "name": *name, "kind": "cli"}, &r); err != nil {
		return err
	}
	path, err := saveDeviceToken(r.Token)
	if err != nil {
		return err
	}
	fmt.Fprintf(cmdOut, "claimed as %v: this computer is the server's Owner device.\nToken kept in %s (0600), and carried by every swbctl request from here.\n", r.Device["name"], path)
	return nil
}

// authPair pairs this computer with a pairing code from the server's screen (Settings →
// Security → Add device): the code says what this device may do, and nothing more.
func authPair(args []string) error {
	fs := flag.NewFlagSet("auth pair", flag.ContinueOnError)
	code := fs.String("code", "", "the pairing code (XXXX-XXXX)")
	name := fs.String("name", "", "this computer's name in the server's device list")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if err := need(pos, 0, "auth pair --code XXXX-XXXX"); err != nil {
		return err
	}
	if strings.TrimSpace(*code) == "" {
		return usagef("usage: swbctl auth pair --code XXXX-XXXX [--name N]")
	}
	var r struct {
		Device map[string]any `json:"device"`
		Token  string         `json:"token"`
	}
	if err := call("POST", "/auth/pair", map[string]any{"code": strings.TrimSpace(*code), "name": *name, "kind": "cli"}, &r); err != nil {
		return err
	}
	path, err := saveDeviceToken(r.Token)
	if err != nil {
		return err
	}
	fmt.Fprintf(cmdOut, "paired as %v (%v): this computer's token is kept in %s (0600).\n", r.Device["name"], r.Device["scope"], path)
	return nil
}

// authCode makes a pairing code for a new device (the Owner's screen does the same). An
// Owner-scope code creates a new confirmer, so the server asks for a confirmation (a stolen
// Owner token alone must not mint a second Owner): the CLI raises a card for that exact
// request, waits for another Owner device to answer it, and carries the card's id. --confirm
// carries a token (sbd_…) or a card (cf_…) another device gave, for scripts.
func authCode(args []string) error {
	fs := flag.NewFlagSet("auth code", flag.ContinueOnError)
	scope := fs.String("scope", "device", "what the new device gets: device, or owner")
	var caps multi
	fs.Var(&caps, "caps", "a capability the code carries (approve; repeatable)")
	minutes := fs.Int("minutes", 10, "how long the code stays valid")
	confirmTok := fs.String("confirm", "", "a confirm token (sbd_…) or card (cf_…) another Owner device gave, for an Owner-scope code")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if err := need(pos, 0, "auth code [flags]"); err != nil {
		return err
	}
	var r struct {
		Code      string `json:"code"`
		ExpiresAt int64  `json:"expires_at"`
	}
	body := map[string]any{"scope": *scope, "caps": []string(caps), "minutes": *minutes}
	done := func() {
		exp := ""
		if r.ExpiresAt > 0 {
			exp = " (until " + time.UnixMilli(r.ExpiresAt).Local().Format("15:04") + ")"
		}
		fmt.Fprintf(cmdOut, "pairing code: %s%v\nOn the new device: swbctl auth pair --code %s\n", r.Code, exp, r.Code)
	}
	err = call("POST", "/auth/pair/code", body, &r)
	if err == nil {
		done()
		return nil
	}
	if *scope != "owner" {
		return err
	}
	if *confirmTok != "" {
		if err := callHeader("POST", "/auth/pair/code", body, &r, map[string]string{"X-Switchboard-Confirm": *confirmTok}); err != nil {
			return err
		}
		done()
		return nil
	}
	if !strings.Contains(err.Error(), "confirm_required") {
		return err
	}
	// the card binds to the exact bytes the retry sends: the same map, marshalled the same
	// way (encoding/json orders a map's keys the same way every time)
	b, _ := json.Marshal(body)
	sum := sha256.Sum256(b)
	purpose := "pair a new Owner device (code: " + strings.Join(caps, ", ") + ")"
	if len(caps) == 0 {
		purpose = "pair a new Owner device"
	}
	var cr struct {
		ConfirmationID string `json:"confirmation_id"`
	}
	if err := call("POST", "/auth/confirmations", map[string]any{"purpose": purpose, "method": "POST", "path": "/api/v1/auth/pair/code", "body_sha256": hex.EncodeToString(sum[:])}, &cr); err != nil {
		return err
	}
	fmt.Fprintf(cmdOut, "an Owner-scope code needs a confirmation: raised %s (%s).\nAnother Owner device must approve it — Settings → Security, or there: swbctl auth answer %s --approve. Waiting…\n", cr.ConfirmationID, purpose, cr.ConfirmationID)
	status, err := waitForConfirmation(cr.ConfirmationID)
	if err != nil {
		return err
	}
	switch status {
	case "approved":
	case "denied":
		return fmt.Errorf("another Owner device denied the confirmation; no code was made")
	case "cancelled":
		return fmt.Errorf("the confirmation was cancelled; no code was made")
	default: // expired, used, anything else: it can't run the request any more
		return fmt.Errorf("the confirmation %s is %s; run the code command again to raise a new one", cr.ConfirmationID, status)
	}
	if err := callHeader("POST", "/auth/pair/code", body, &r, map[string]string{"X-Switchboard-Confirm": cr.ConfirmationID}); err != nil {
		return err
	}
	done()
	return nil
}

// authRevoke revokes a device. A device-scope device needs no confirmation; an Owner device
// does (a stolen Owner token alone must not cut the Owner's other devices off): the CLI raises
// a confirmation card for that exact request, waits for another Owner device to answer it,
// and then carries the card's id on the revoke. --confirm carries a token (sbd_…) or a card
// (cf_…) another device gave, for scripts.
func authRevoke(id, confirmTok string) error {
	path := "/auth/devices/" + url.PathEscape(id) + "/revoke"
	body := map[string]any{} // the card's body hash binds to these exact bytes
	revoked := func() {
		fmt.Fprintln(cmdOut, "device revoked: its next request is refused, and its streams closed")
	}
	if confirmTok != "" {
		if err := callHeader("POST", path, body, nil, map[string]string{"X-Switchboard-Confirm": confirmTok}); err != nil {
			return err
		}
		revoked()
		return nil
	}
	// an Owner device that isn't revoked needs the confirmation; a device-scope one doesn't.
	// When the list can't be read (an older server), the revoke goes as it is and the server
	// decides.
	name, owner, alreadyRevoked := "", false, false
	if ds, err := authDevices(); err == nil {
		for _, d := range ds {
			if fmt.Sprint(d["id"]) != id {
				continue
			}
			name, _ = d["name"].(string)
			scope, _ := d["scope"].(string)
			rv, _ := d["revoked_at"].(float64)
			owner = scope == "owner" && rv == 0
			alreadyRevoked = rv != 0
		}
	}
	if alreadyRevoked {
		fmt.Fprintf(cmdOut, "device %s is already revoked\n", id)
		return nil
	}
	if !owner {
		if err := call("POST", path, body, nil); err != nil {
			return err
		}
		revoked()
		return nil
	}
	sum := sha256.Sum256([]byte("{}"))
	purpose := "revoke device " + id
	if name != "" {
		purpose = "revoke device " + name + " (" + id + ")"
	}
	var r struct {
		ConfirmationID string `json:"confirmation_id"`
	}
	if err := call("POST", "/auth/confirmations", map[string]any{"purpose": purpose, "method": "POST", "path": "/api/v1" + path, "body_sha256": hex.EncodeToString(sum[:])}, &r); err != nil {
		return err
	}
	fmt.Fprintf(cmdOut, "revoking an Owner device needs a confirmation: raised %s (%s).\nAnother Owner device must approve it — Settings → Security, or there: swbctl auth answer %s --approve. Waiting…\n", r.ConfirmationID, purpose, r.ConfirmationID)
	status, err := waitForConfirmation(r.ConfirmationID)
	if err != nil {
		return err
	}
	switch status {
	case "approved":
	case "denied":
		return fmt.Errorf("another Owner device denied the confirmation; the device stays")
	case "cancelled":
		return fmt.Errorf("the confirmation was cancelled; the device stays")
	default: // expired, used, anything else: it can't run the request any more
		return fmt.Errorf("the confirmation %s is %s; run the revoke again to raise a new one", r.ConfirmationID, status)
	}
	if err := callHeader("POST", path, body, nil, map[string]string{"X-Switchboard-Confirm": r.ConfirmationID}); err != nil {
		return err
	}
	revoked()
	return nil
}

// authDevices lists the server's devices (best effort: the caller treats an error as "the
// list can't be read").
func authDevices() ([]map[string]any, error) {
	var ds []map[string]any
	if err := call("GET", "/auth/devices", nil, &ds); err != nil {
		return nil, err
	}
	return ds, nil
}

// waitForConfirmation watches a raised card until another device answers it (or it expires
// or is cancelled): the card's life is 10 minutes.
func waitForConfirmation(id string) (string, error) {
	deadline := time.Now().Add(11 * time.Minute)
	for time.Now().Before(deadline) {
		var cs []map[string]any
		if err := call("GET", "/auth/confirmations", nil, &cs); err != nil {
			return "", err
		}
		for _, c := range cs {
			if fmt.Sprint(c["id"]) != id {
				continue
			}
			st, _ := c["status"].(string)
			switch st {
			case "pending":
			default:
				return st, nil
			}
		}
		time.Sleep(time.Second)
	}
	return "", fmt.Errorf("the confirmation %s is still waiting (cards live 10 minutes; answer it or run the revoke again)", id)
}

// authConfirm issues a confirm token for a request another device (or this one, with the
// bootstrap secret) would otherwise have to approve: scripts calling an owner+confirm route
// carry the token on it.
func authConfirm(args []string) error {
	fs := flag.NewFlagSet("auth confirm", flag.ContinueOnError)
	purpose := fs.String("purpose", "", "what the request does, in words (shown to whoever confirms)")
	method := fs.String("method", "POST", "the request's method")
	path := fs.String("path", "", "the request's path (/api/v1/…)")
	body := fs.String("body", "", "the request's body (for its hash)")
	bodyFile := fs.String("body-file", "", "file holding the request's body (for its hash)")
	secret := fs.String("secret", "", "the bootstrap secret, when no Owner device is around")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if err := need(pos, 0, "auth confirm --purpose P --path /api/v1/… [--body-file F | --body B] [--secret SBO-…]"); err != nil {
		return err
	}
	if *path == "" {
		return usagef("usage: swbctl auth confirm --purpose P --path /api/v1/… [--body-file F | --body B]")
	}
	bodyText := *body
	if *bodyFile != "" {
		if bodyText != "" {
			return usagef("give --body or --body-file, not both")
		}
		b, err := os.ReadFile(*bodyFile)
		if err != nil {
			return err
		}
		bodyText = string(b)
	}
	sum := sha256.Sum256([]byte(bodyText))
	var r struct {
		Token     string `json:"token"`
		ExpiresAt int64  `json:"expires_at"`
	}
	req := map[string]any{"purpose": *purpose, "method": *method, "path": *path, "body_sha256": hex.EncodeToString(sum[:])}
	if *secret != "" {
		argvWarning("--secret") // the secret is on the command line: shell history and process list
		req["secret"] = *secret
	}
	if err := call("POST", "/auth/confirm", req, &r); err != nil {
		return err
	}
	exp := ""
	if r.ExpiresAt > 0 {
		exp = " (2 minutes: it's single-use and bound to this method, path and body)"
	}
	fmt.Fprintf(cmdOut, "confirm token:%v\n\n  %s\n\nCarry it as X-Switchboard-Confirm on the request.\n", exp, r.Token)
	return nil
}
