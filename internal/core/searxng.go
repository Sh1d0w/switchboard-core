package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"text/template"
	"time"
)

// The built-in web search is a SearXNG container the control plane runs for itself. It sits
// on Docker's default bridge (it needs the internet; never a chat's network) and publishes
// no port: it listens on a unix socket in a directory only this user can open, which the
// control plane dials. Its settings are rendered from internal/core/searxng/settings.yml,
// with a secret key kept in the vault, and mounted read-only.

// The pinned image. SearXNG publishes a dated build per commit; this one is from
// 2026-11-20 (a week before it was pinned). A new Switchboard build with a new pin recreates
// the container on its next start or search (its label holds a hash of image and settings).
const (
	searxngVersion = "2026.11.20-cd6d28091"
	searxngImage   = "searxng/searxng@sha256:b513f1ad02c1b0a985d801190eafc3cbcacdf661de8b1fe7b54fa67bafe97a7e"
	searxngName    = "sb-searxng"
	// argsVersion changes when the docker run line below changes, so containers are recreated
	searxngArgsVersion = "1"
)

//go:embed searxng/settings.yml
var searxngTemplate string

const searxngSecretKey = "searxng_secret_key" // sealed setting

// searxngConfig is what the settings template is filled with.
type searxngConfig struct {
	Version   string
	SecretKey string
	Proxies   []string
}

// renderSearxngSettings fills the settings template.
func renderSearxngSettings(tmpl string, c searxngConfig) (string, error) {
	t, err := template.New("settings.yml").Option("missingkey=error").Parse(tmpl)
	if err != nil {
		return "", fmt.Errorf("SearXNG settings template: %v", err)
	}
	var b bytes.Buffer
	if err := t.Execute(&b, c); err != nil {
		return "", fmt.Errorf("SearXNG settings template: %v", err)
	}
	return b.String(), nil
}

// searxng manages the built-in instance.
type searxng struct {
	mu        sync.Mutex // one start, stop or check at a time
	stateMu   sync.Mutex
	starting  bool
	lastErr   string
	lastErrAt time.Time
	version   string // what the running instance reported
	engines   []string
	client    *http.Client
	run       *startRun // the start under way (kickSearxng)
	failedAt  time.Time // the last start that failed, and why
	failErr   error
}

// startRun is one start of the instance that searches wait for.
type startRun struct {
	done chan struct{}
	err  error
}

// kickSearxng makes sure the built-in instance runs (starting it, or replacing one that
// fails its health check) in the background, once for all the searches that find it down.
// A start that failed isn't tried again for a minute.
func (e *Engine) kickSearxng() *startRun {
	s := &e.web.sx
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.run != nil {
		return s.run
	}
	if s.failErr != nil && time.Since(s.failedAt) < time.Minute {
		r := &startRun{done: make(chan struct{}), err: s.failErr}
		close(r.done)
		return r
	}
	r := &startRun{done: make(chan struct{})}
	started := e.goBG(func() {
		ctx, cancel := context.WithTimeout(e.bgCtx, 12*time.Minute)
		defer cancel()
		err := e.ensureSearxng(ctx, false, false)
		s.stateMu.Lock()
		s.run, s.failErr = nil, err
		if err != nil {
			s.failedAt = time.Now()
		}
		s.stateMu.Unlock()
		r.err = err
		close(r.done)
	})
	if !started { // shutting down
		r.err = errors.New("switchboard is shutting down")
		close(r.done)
		return r
	}
	s.run = r
	return r
}

func (e *Engine) searxngDir() string  { return filepath.Join(e.cfg.DataDir, "searxng") }
func (e *Engine) searxngSock() string { return filepath.Join(e.cfg.RunDir, "sx", "searxng.sock") }

func (s *searxng) setErr(err error) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if err == nil {
		s.lastErr = ""
		return
	}
	s.lastErr, s.lastErrAt = err.Error(), time.Now()
}

// httpClient dials the instance's socket, whatever the URL says.
func (e *Engine) searxngClient() *http.Client {
	s := &e.web.sx
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.client == nil {
		sock := e.searxngSock()
		s.client = &http.Client{
			Timeout:       15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, // (a bang query redirects)
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, "unix", sock)
				},
				MaxIdleConns:    8,
				IdleConnTimeout: 60 * time.Second,
			},
		}
	}
	return s.client
}

// searxngSettings renders this instance's settings: the user's copy of the template when
// there is one (<data>/searxng/settings.template.yml), else the built-in one.
func (e *Engine) searxngSettings() (string, error) {
	key, err := e.st.SealedSetting(searxngSecretKey)
	if err != nil || key == "" { // none yet, or the vault lost it: a new one does no harm
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return "", err
		}
		key = hex.EncodeToString(b)
		if err := e.st.SetSealedSetting(searxngSecretKey, key); err != nil {
			return "", err
		}
	}
	tmpl := searxngTemplate
	if b, err := os.ReadFile(filepath.Join(e.searxngDir(), "settings.template.yml")); err == nil {
		tmpl = string(b)
	}
	return renderSearxngSettings(tmpl, searxngConfig{Version: searxngVersion, SecretKey: key, Proxies: e.webProxies()})
}

// searxngArgs is the docker run command line of the instance.
func searxngArgs(name, hash, instance, cfgDir, sockDir string, uid, gid int) []string {
	health := `python3 -c "import socket,sys; s=socket.socket(socket.AF_UNIX); s.settimeout(4); s.connect('/run/sb/searxng.sock'); ` +
		`s.sendall(b'GET /healthz HTTP/1.0\r\nHost: localhost\r\n\r\n'); sys.exit(0 if b' 200 ' in s.recv(64) else 1)"`
	return []string{"run", "-d", "--pull=never", "--name", name,
		"--label", "switchboard=1", "--label", "switchboard.searxng=1",
		"--label", "switchboard.instance=" + instance, "--label", "switchboard.searxng.config=" + hash,
		"--network", "bridge", // the internet, through Docker's default bridge; never a chat's network
		"--restart", "unless-stopped",
		"--user", fmt.Sprintf("%d:%d", uid, gid),
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--read-only",
		"--memory", "512m", "--memory-swap", "512m", "--cpus", "1", "--pids-limit", "256",
		"--tmpfs", "/var/cache/searxng:mode=1777,size=64m", "--tmpfs", "/tmp:mode=1777,size=64m",
		"-e", "FORCE_OWNERSHIP=false", // (the entrypoint would chown its folders otherwise)
		"-e", "GRANIAN_UDS=/run/sb/searxng.sock", "-e", "GRANIAN_UDS_PERMISSIONS=384", // 0600
		"-e", "GRANIAN_WORKERS=1",
		// --mount, not -v: a missing folder (after a reboot) fails the start instead of being
		// created by Docker as root
		"--mount", "type=bind,src=" + cfgDir + ",dst=/etc/searxng,readonly",
		"--mount", "type=bind,src=" + sockDir + ",dst=/run/sb",
		"--health-cmd", health, "--health-interval", "30s", "--health-timeout", "6s",
		"--health-retries", "3", "--health-start-period", "20s",
		searxngImage}
}

// searxngContainer finds the instance's container name: sb-searxng, unless another control
// plane on this Docker has it (then sb-searxng-<this instance>).
func (e *Engine) searxngContainer(ctx context.Context) string {
	if out, err := docker(ctx, "ps", "-a", "--filter", "label=switchboard.searxng=1", "--filter", "label=switchboard.instance="+e.instance, "--format", "{{.Names}}"); err == nil {
		if names := strings.Fields(out); len(names) > 0 {
			return names[0] // ours, whatever it's called
		}
	}
	out, err := docker(ctx, "inspect", "-f", `{{index .Config.Labels "switchboard.instance"}}`, searxngName)
	if err != nil || strings.TrimSpace(out) == e.instance {
		return searxngName
	}
	return searxngName + "-" + e.instance[:min(8, len(e.instance))]
}

type sxContainer struct {
	exists, running       bool
	hash, image, instance string
	health                string
}

func inspectSearxng(ctx context.Context, name string) sxContainer {
	out, err := docker(ctx, "inspect", "-f",
		`{{.State.Running}}|{{index .Config.Labels "switchboard.searxng.config"}}|{{.Config.Image}}|{{index .Config.Labels "switchboard.instance"}}|{{if .State.Health}}{{.State.Health.Status}}{{end}}`, name)
	if err != nil {
		return sxContainer{}
	}
	p := strings.SplitN(strings.TrimSpace(out), "|", 5)
	if len(p) < 5 {
		return sxContainer{}
	}
	return sxContainer{exists: true, running: p[0] == "true", hash: p[1], image: p[2], instance: p[3], health: p[4]}
}

// ensureSearxng makes sure the built-in instance runs with the current image and settings,
// starting or recreating it as needed (pull = fetch the image again even when present).
func (e *Engine) ensureSearxng(ctx context.Context, recreate, pull bool) error {
	s := &e.web.sx
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stateMu.Lock()
	s.starting = true
	s.stateMu.Unlock()
	defer func() {
		s.stateMu.Lock()
		s.starting = false
		s.stateMu.Unlock()
	}()
	err := e.ensureSearxngLocked(ctx, recreate, pull)
	if !errors.Is(err, errNotBuiltin) { // (not an error of the instance)
		s.setErr(err)
	}
	return err
}

var errNotBuiltin = errors.New("web search doesn't use the built-in SearXNG")

func (e *Engine) ensureSearxngLocked(ctx context.Context, recreate, pull bool) error {
	if e.webMode() != webBuiltin { // (switched while this waited for the lock)
		return errNotBuiltin
	}
	settings, err := e.searxngSettings()
	if err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(searxngImage + "\x00" + searxngArgsVersion + "\x00" + settings))
	hash := hex.EncodeToString(sum[:])[:16]
	name := e.searxngContainer(ctx)
	c := inspectSearxng(ctx, name)
	if c.exists && c.instance != e.instance {
		return fmt.Errorf("the container %s belongs to another Switchboard server", name)
	}
	if c.exists && !recreate && !pull && c.hash == hash {
		if c.running && e.searxngHealthy(ctx) {
			return nil
		}
		if !c.running { // stopped, or its socket folder went with a reboot: start it again
			if err := os.MkdirAll(filepath.Dir(e.searxngSock()), 0o700); err == nil {
				if _, err := docker(ctx, "start", name); err == nil {
					return e.waitSearxng(ctx, 40*time.Second)
				}
			}
		} else if err := e.waitSearxng(ctx, 20*time.Second); err == nil {
			return nil
		}
	}
	dir, sockDir := e.searxngDir(), filepath.Dir(e.searxngSock())
	if strings.Contains(dir+sockDir, ",") {
		return fmt.Errorf("the data and runtime folders can't contain a comma (Docker's --mount): %s, %s", dir, sockDir)
	}
	// the image first: a failed download leaves the running container alone
	if pull || imageID(ctx, searxngImage) == "" {
		log.Printf("web search: pulling SearXNG %s", searxngVersion)
		pctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		_, err := docker(pctx, "pull", "-q", searxngImage)
		cancel()
		if err != nil {
			return fmt.Errorf("couldn't download SearXNG: %v", err)
		}
		if e.webMode() != webBuiltin { // (switched off during the download)
			return errNotBuiltin
		}
	}
	if c.exists {
		if _, err := docker(ctx, "rm", "-fv", name); err != nil {
			return err
		}
	}
	for _, d := range []string{dir, sockDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
		if err := SecureDir(d); err != nil {
			return err
		}
	}
	_ = os.Remove(e.searxngSock())
	if err := writeFileInPlace(filepath.Join(dir, "settings.yml"), []byte(settings), 0o600); err != nil {
		return err
	}
	if _, err := docker(ctx, searxngArgs(name, hash, e.instance, dir, sockDir, os.Getuid(), os.Getgid())...); err != nil {
		return fmt.Errorf("couldn't start SearXNG: %v", err)
	}
	log.Printf("web search: started %s (SearXNG %s)", name, searxngVersion)
	return e.waitSearxng(ctx, 60*time.Second)
}

// writeFileInPlace rewrites a file without replacing it (a bind mount may pin its inode).
func writeFileInPlace(path string, b []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(path, mode)
	}
	return err
}

// waitSearxng waits for the instance to answer, then notes its version and engines.
func (e *Engine) waitSearxng(ctx context.Context, d time.Duration) error {
	deadline := time.Now().Add(d)
	for {
		if e.searxngHealthy(ctx) {
			e.readSearxngConfig(ctx)
			return nil
		}
		if time.Now().After(deadline) {
			// (its log goes to the server's log, not the error: it may hold others' queries)
			logs, _ := docker(ctx, "logs", "--tail", "5", e.searxngContainer(ctx))
			log.Printf("web search: SearXNG didn't become ready; its last lines:\n%s", logs)
			return errors.New("SearXNG didn't become ready (see `docker logs` of its container)")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (e *Engine) searxngHealthy(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://searxng/healthz", nil)
	resp, err := e.searxngClient().Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<10))
	resp.Body.Close()
	return resp.StatusCode == 200
}

// readSearxngConfig notes the version and enabled engines the instance reports.
func (e *Engine) readSearxngConfig(ctx context.Context) {
	version, engines, err := fetchSearxngConfig(ctx, e.searxngClient(), "http://searxng", nil)
	if err != nil {
		return
	}
	s := &e.web.sx
	s.stateMu.Lock()
	s.version, s.engines = version, engines
	s.stateMu.Unlock()
}

// fetchSearxngConfig reads an instance's /config: its version and enabled engines.
func fetchSearxngConfig(ctx context.Context, c *http.Client, base string, auth func(*http.Request)) (string, []string, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(base, "/")+"/config", nil)
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("User-Agent", "Switchboard")
	if auth != nil {
		auth(req)
	}
	resp, err := c.Do(req)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var cfg struct {
		Version string `json:"version"`
		Engines []struct {
			Name    string `json:"name"`
			Enabled bool   `json:"enabled"`
		} `json:"engines"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&cfg); err != nil {
		return "", nil, err
	}
	var engines []string
	for _, en := range cfg.Engines {
		if en.Enabled {
			engines = append(engines, en.Name)
		}
	}
	return cfg.Version, engines, nil
}

// stopSearxng removes the built-in instance (web search off, or the user's own instance).
func (e *Engine) stopSearxng(ctx context.Context) {
	s := &e.web.sx
	s.mu.Lock() // (after a download under way: it checks the mode again when done)
	defer s.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if e.webMode() == webBuiltin { // (switched back while this waited for the lock)
		return
	}
	name := e.searxngContainer(ctx)
	if c := inspectSearxng(ctx, name); c.exists && c.instance == e.instance {
		if _, err := docker(ctx, "rm", "-fv", name); err != nil {
			log.Printf("web search: %v", err)
		}
	}
	s.stateMu.Lock()
	s.version, s.engines = "", nil
	s.stateMu.Unlock()
}

// StartWebSearch runs at startup: a built-in instance that exists is brought up to date and
// started (a new pinned image or new settings recreate it). One that was never started
// waits for the first search, so a fresh install downloads nothing it doesn't use.
func (e *Engine) StartWebSearch() {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	if e.webMode() != webBuiltin {
		if e.webMode() == webOff || e.webMode() == webCustom {
			if c := inspectSearxng(ctx, e.searxngContainer(ctx)); c.exists {
				e.stopSearxng(ctx)
			}
		}
		return
	}
	if c := inspectSearxng(ctx, e.searxngContainer(ctx)); !c.exists {
		return
	}
	if err := e.ensureSearxng(ctx, false, false); err != nil {
		log.Printf("web search: %v", err)
	}
}
