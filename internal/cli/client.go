package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/api"
	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// The client side of the API: every request goes to SB_ADDR's /api/v1, says which client
// level this swbctl speaks (Switchboard-Client-Api), and the first answer's levels
// (Switchboard-Api) are checked against what this swbctl needs (docs/site/reference/versions.md).

var base = envOr("SB_ADDR", "http://127.0.0.1:7777")

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

var (
	// clientAPI is the level this swbctl speaks, clientMin the oldest server level it works
	// with (tests change them).
	clientAPI = core.APIVersion
	clientMin = core.APIMin
	// hintOut takes the one line said when a refusal may come from a server of another level.
	hintOut io.Writer = os.Stderr

	// the server's clients (transport.go: no proxy, plain http only to this computer or the mesh)
	httpClient   = serverClient(10 * time.Minute)
	streamClient = serverClient(0) // (a stream stays open as long as it's followed)
)

// selfUpdateHint follows a 426: this swbctl is older than the server serves.
const selfUpdateHint = "run: swbctl self-update"

// serverLevels is what this process learned of the server's levels.
var serverLevels struct {
	mu       sync.Mutex
	checked  bool
	known    bool
	min, max int
	version  string
	hinted   bool
}

// parseRange reads a Switchboard-Api header: "<api_min>-<api>". An api of 0 or below isn't a
// level (no comparison, as in the apps); an api_min is taken as given.
func parseRange(h string) (lo, hi int, ok bool) {
	a, b, found := strings.Cut(strings.TrimSpace(h), "-")
	if !found {
		return 0, 0, false
	}
	lo, err1 := strconv.Atoi(a)
	hi, err2 := strconv.Atoi(b)
	return lo, hi, err1 == nil && err2 == nil && lo <= hi && hi > 0
}

// health asks /health for the server's version and levels (a server from before the range
// has no api_min and no header: api_min is its api; a present api_min is taken as given, and
// an api of 0 or below is no level). answered is false when it couldn't be asked or gave no
// JSON (worth asking again later); ok, when it said its levels.
func health() (version string, lo, hi int, ok, answered bool) {
	req, err := http.NewRequest("GET", base+"/api/v1/health", nil)
	if err != nil {
		return "", 0, 0, false, false
	}
	req.Header.Set(api.ClientAPIHeader, strconv.Itoa(clientAPI))
	resp, err := serverClient(15 * time.Second).Do(req)
	if err != nil {
		return "", 0, 0, false, false
	}
	defer resp.Body.Close()
	var h struct {
		Version string `json:"version"`
		API     *int   `json:"api"`
		APIMin  *int   `json:"api_min"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&h) != nil {
		return "", 0, 0, false, false
	}
	if lo, hi, ok := parseRange(resp.Header.Get(api.APIRangeHeader)); ok {
		return h.Version, lo, hi, true, true
	}
	if h.API == nil || *h.API <= 0 {
		return h.Version, 0, 0, false, true
	}
	lo = *h.API
	if h.APIMin != nil {
		lo = *h.APIMin
	}
	return h.Version, lo, *h.API, true, true
}

// checkLevels runs on the first answer (resp) or, before a first request that changes
// something, on /health (resp nil): a server older than this swbctl needs is an error, before
// anything else is done with it. Once the server said its levels (or answered /health without
// them: a server from before them) it isn't asked again; a /health that failed is retried next
// time.
func checkLevels(resp *http.Response) error {
	s := &serverLevels
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.checked {
		return nil
	}
	if resp != nil {
		s.min, s.max, s.known = parseRange(resp.Header.Get(api.APIRangeHeader))
	}
	answered := s.known
	if !s.known {
		s.version, s.min, s.max, s.known, answered = health()
	}
	s.checked = answered
	if s.known && s.max < clientMin {
		if s.version == "" {
			s.version, _, _, _, _ = health()
		}
		return &ExitError{Code: ExitFailed, Err: fmt.Errorf("this server (%s, level %d) is older than swbctl needs (%d): swbctl server update",
			orUnknown(s.version), s.max, clientMin)}
	}
	return nil
}

func orUnknown(s string) string {
	if s == "" {
		return "version unknown"
	}
	return s
}

// serverLevel is the server's level, 0 when it didn't say one.
func serverLevel() (int, error) {
	if err := checkLevels(nil); err != nil {
		return 0, err
	}
	s := &serverLevels
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.known {
		return 0, nil
	}
	return s.max, nil
}

// needLevel refuses a flag a server below level doesn't know: it would ignore the field and
// answer as if it were saved.
func needLevel(level int, what string) error {
	have, err := serverLevel()
	if err != nil {
		return err
	}
	if have == 0 {
		return fmt.Errorf("couldn't read this server's API level (level %d or later has %s): try again, or run swbctl server update", level, what)
	}
	if have < level {
		return fmt.Errorf("this server (level %d) has no %s: swbctl server update", have, what)
	}
	return nil
}

// levelHint is the one stderr line for a 400 or 404 from a server of another level: the
// command may be one it doesn't know (older), or one it changed (newer).
func levelHint() {
	s := &serverLevels
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.known || s.hinted || s.max == clientAPI {
		return
	}
	s.hinted = true
	which, fix := "newer", "swbctl self-update"
	if s.max < clientAPI {
		which, fix = "older", "swbctl server update"
	}
	fmt.Fprintf(hintOut, "(the server is %s than this swbctl: it speaks level %d, this swbctl %d; %s brings them together)\n", which, s.max, clientAPI, fix)
}

// request is an API request with the client level and, when this computer has one, its
// device token on it (the server's device auth: SWB_DEVICE_TOKEN, else the token file).
func request(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, base+"/api/v1"+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set(api.ClientAPIHeader, strconv.Itoa(clientAPI))
	if tok := deviceToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	return req, nil
}

// The device token: this computer's identity with a server (swbctl auth claim/pair keeps
// it). SWB_DEVICE_TOKEN wins over the token file (scripts and tests), which wins over
// nothing: without one, requests go unpaired (which the server's mode decides for).
//
// The token file is keyed by the server: a token is only ever sent to the server it was
// issued by, so pointing SB_ADDR at a scratch server can't leak the live server's token to
// it (and claiming against a scratch one can't replace the live server's token).
func deviceToken() string {
	if v := strings.TrimSpace(os.Getenv("SWB_DEVICE_TOKEN")); v != "" {
		return v
	}
	path := deviceTokenPath()
	if path == "" {
		return ""
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// deviceTokenPath is this server's token file: $SWB_DEVICE_TOKEN_FILE when set, else
// <config>/switchboard/device-tokens/<the server's fingerprint> ("" when there's no config
// directory).
func deviceTokenPath() string {
	if path := os.Getenv("SWB_DEVICE_TOKEN_FILE"); path != "" {
		return path
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "switchboard", "device-tokens", serverKey())
}

// serverKey fingerprints the server a device token belongs to: the normalised base URL,
// hashed (a filename that reveals nothing of the address, stable across runs). The
// normalisation folds what can't make a different server: scheme and host case, a default
// port, a trailing slash. A path is kept: two servers can live under one host.
func serverKey() string {
	normalized := base
	if u, err := url.Parse(base); err == nil {
		u.Scheme = strings.ToLower(u.Scheme)
		if h, p, ok := strings.Cut(u.Host, ":"); ok &&
			((u.Scheme == "http" && p == "80") || (u.Scheme == "https" && p == "443")) {
			u.Host = h
		}
		u.Host = strings.ToLower(u.Host)
		u.RawQuery, u.Fragment = "", ""
		u.Path = strings.TrimSuffix(u.Path, "/")
		normalized = u.String()
	}
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])[:16]
}

// saveDeviceToken keeps a token claim or pair gave, owner-only (the file others can't read),
// under this server's name: the token is only ever sent to the server that issued it.
func saveDeviceToken(tok string) (string, error) {
	path := deviceTokenPath()
	if path == "" {
		return "", errors.New("no config directory to keep the token in: set SWB_DEVICE_TOKEN_FILE")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o700); err != nil { // (MkdirAll leaves an existing directory's mode alone)
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".device-token-*") // fresh, owner-only from the first byte
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // (a no-op once the rename lands)
	if _, err := tmp.WriteString(tok + "\n"); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Sync(); err != nil { // durable before the rename lands
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return "", err
	}
	if d, err := os.Open(dir); err == nil { // the rename itself, durable
		_ = d.Sync()
		d.Close()
	}
	return path, nil
}

// send does req and checks the levels on the first answer. An answer of 300 or more is an
// error with the server's words (426: this swbctl is too old).
func send(c *http.Client, req *http.Request) (*http.Response, error) {
	if _, err := serverTransport(); err != nil { // (SB_ADDR refused: said once, plainly)
		return nil, err
	}
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		if err := checkLevels(nil); err != nil {
			return nil, err
		}
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cannot reach the Switchboard server at %s: %v", base, err)
	}
	if err := checkLevels(resp); err != nil {
		resp.Body.Close()
		return nil, err
	}
	if resp.StatusCode < 300 {
		return resp, nil
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var e map[string]string
	msg := fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	if json.Unmarshal(b, &e) == nil && e["error"] != "" {
		msg = e["error"]
	}
	switch resp.StatusCode {
	case http.StatusUpgradeRequired:
		return nil, fmt.Errorf("%s\n%s", msg, selfUpdateHint)
	case http.StatusNotFound, http.StatusBadRequest:
		levelHint()
	}
	return nil, fmt.Errorf("%s", msg)
}

// stream opens a project's event stream (Server-Sent Events) from since.
func stream(projectID string, since int64) (*http.Response, error) {
	req, err := request(context.Background(), "GET", fmt.Sprintf("/stream?project=%s&since=%d", projectID, since), nil)
	if err != nil {
		return nil, err
	}
	return send(streamClient, req)
}

func call(method, path string, body, out any) error {
	return callCtx(context.Background(), method, path, body, out)
}

// callCtx is call, ended early when ctx is.
func callCtx(ctx context.Context, method, path string, body, out any) error {
	b, err := callBytes(ctx, method, path, body)
	if err != nil {
		return err
	}
	if out != nil && len(b) > 0 {
		return json.Unmarshal(b, out)
	}
	return nil
}

// callRaw is call for an answer that isn't JSON (a skill's file): its bytes.
func callRaw(method, path string) ([]byte, error) {
	return callBytes(context.Background(), method, path, nil)
}

func callBytes(ctx context.Context, method, path string, body any) ([]byte, error) {
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
	}
	return sendConfirmed(ctx, method, path, b, "", "")
}

// sendConfirmed does method+path with the bytes that go on the wire, and on the server's
// 409 confirm_required gets a confirm credential and sends the request again — the dance every
// owner+confirm route asks of a client. A card (raised here, or given) is waited for on
// GET /auth/confirmations/{id} and the request is sent once it is approved, not re-sent while
// it waits. cred is a token or card id from the caller's own flags (sent on the first try);
// purpose is what a raised card says ("": the method and target).
func sendConfirmed(ctx context.Context, method, path string, body []byte, cred, purpose string) ([]byte, error) {
	target := api.CanonicalTarget("/api/v1" + path)
	if purpose == "" {
		purpose = "swbctl " + method + " " + target
	}
	awaited := false
	for {
		out, err := sendOnce(ctx, method, path, body, cred)
		if err == nil {
			return out, nil
		}
		switch {
		case cred == "" && err.Error() == "confirm_required":
			sum := sha256.Sum256(body)
			if cred, err = confirmCredential(method, target, hex.EncodeToString(sum[:]), purpose, sayOut); err != nil {
				return nil, err
			}
			if isCard(cred) {
				if err := awaitCard(ctx, cred, sayOut); err != nil {
					return nil, err
				}
				awaited = true
			}
			continue
		case cred != "" && isCard(cred) && !awaited && err.Error() == "confirm_pending":
			// a card given from elsewhere (--confirm, SWB_CONFIRM) that isn't answered yet:
			// wait for its answer, then send the request once more
			if err := awaitCard(ctx, cred, sayOut); err != nil {
				return nil, err
			}
			awaited = true
			continue
		}
		return nil, err
	}
}

// sendOnce does method+path with a confirm credential ("": none), as it is.
func sendOnce(ctx context.Context, method, path string, body []byte, cred string) ([]byte, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := request(ctx, method, path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if cred != "" {
		req.Header.Set("X-Switchboard-Confirm", cred)
	}
	resp, err := send(httpClient, req) // >= 300: an error with the server's words
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}

// sayOut is where a command says what a confirmation waits for.
func sayOut(text string) { fmt.Fprintln(cmdOut, text) }

// isCard says whether a confirm credential is a card's id (cf…) rather than a confirm token
// (sbd_…): a card runs the request only once another Owner device approved it.
func isCard(cred string) bool { return cred != "" && !strings.HasPrefix(cred, "sbd_") }

// awaitCard polls a card (GET /auth/confirmations/{id}) until another device answers it: nil
// once it is approved, an error that says why when it is denied, cancelled or expired, or when
// it is still waiting after cardWaitLimit (cards live 10 minutes).
func awaitCard(ctx context.Context, id string, say func(string)) error {
	deadline := time.Now().Add(cardWaitLimit)
	said := false
	for {
		var c struct {
			Status string `json:"status"`
		}
		if err := callCtx(ctx, "GET", "/auth/confirmations/"+url.PathEscape(id), nil, &c); err != nil {
			return err
		}
		switch c.Status {
		case "approved":
			return nil
		case "pending":
		case "denied":
			return fmt.Errorf("another Owner device denied the confirmation %s: nothing was changed", id)
		case "cancelled":
			return fmt.Errorf("the confirmation %s was cancelled: nothing was changed", id)
		case "issued":
			return fmt.Errorf("%s records a confirm token, not a card to wait for: pass the token itself (sbd_…)", id)
		default: // expired, used: it can't run the request any more
			return fmt.Errorf("the confirmation %s is %s: run the command again to raise a new one", id, c.Status)
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("the confirmation %s is still waiting (cards live 10 minutes): answer it, or run the command again", id)
		}
		if !said {
			say("Waiting for another Owner device to approve…")
			said = true
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(confirmRetryDelay):
		}
	}
}

// confirmCredential is the confirm credential for one confirmed request: SWB_CONFIRM as
// given, else one the bootstrap secret (SWB_CONFIRM_SECRET) issues, else a card this computer
// raises and waits for another Owner device (or the bootstrap secret) to approve.
func confirmCredential(method, target, bodySHA256, purpose string, say func(string)) (string, error) {
	if cred := strings.TrimSpace(os.Getenv("SWB_CONFIRM")); cred != "" {
		return cred, nil
	}
	return issueConfirm(strings.TrimSpace(os.Getenv("SWB_CONFIRM_SECRET")), method, target, bodySHA256, purpose,
		"or set SWB_CONFIRM_SECRET to the bootstrap secret and run it again to confirm with the secret.", say)
}

// issueConfirm gets a credential for one confirmed request: the bootstrap secret issues a
// token, and with no secret a card is raised for another Owner device to answer.
func issueConfirm(secret, method, target, bodySHA256, purpose, retryHint string, say func(string)) (string, error) {
	req := map[string]any{"purpose": purpose, "method": method, "path": target, "body_sha256": bodySHA256}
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
	say(fmt.Sprintf("Raised confirmation %s: approve it on another Owner device (Settings → Security on it), %s", r.ConfirmationID, retryHint))
	return r.ConfirmationID, nil
}

func printJSON(v any) {
	b, _ := json.MarshalIndent(v, "", "  ")
	fmt.Fprintln(cmdOut, string(b))
}
