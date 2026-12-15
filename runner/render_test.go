package runner

import (
	"bufio"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The image's renderer (render.ts), where the tests that draw find it: Chrome for Testing's
// chrome-headless-shell, off PATH (images/base/Dockerfile's render stage).
const renderer = "/usr/lib/switchboard/render/chrome-headless-shell"

// chatImage: these tests run in the chat image (a container), or where asked (env).
func chatImage() bool {
	_, err := os.Stat("/.dockerenv")
	return err == nil
}

// needImage skips a test that draws or records outside the chat image (unless env asks for it),
// and in the chat image fails it for a tool the image has that is missing: a skip there would
// hide a broken image (browser-sidecar plan §9.5). A tool is a command on PATH or an absolute path.
func needImage(t *testing.T, env string, tools ...string) {
	t.Helper()
	if !chatImage() && os.Getenv(env) == "" {
		t.Skipf("runs in a container (the chat image) or with %s=1", env)
	}
	for _, tool := range tools {
		var err error
		if filepath.IsAbs(tool) {
			_, err = os.Stat(tool)
		} else {
			_, err = exec.LookPath(tool)
		}
		if err == nil {
			continue
		}
		if chatImage() {
			t.Fatalf("%s is missing from the chat image", tool)
		}
		t.Skipf("%s is not installed (it is in the chat image)", tool)
	}
}

// noBrowserEnv: a chat without a browser (no cdp.sock, no endpoint): renders must not need one.
func noBrowserEnv(t *testing.T) []string {
	var env []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "SB_BROWSER_CDP=") && !strings.HasPrefix(e, "SB_SOCK_DIR=") {
			env = append(env, e)
		}
	}
	return append(env, "SB_SOCK_DIR="+t.TempDir())
}

// standInBrowser starts the image's renderer with a debugging port, a stand-in for the chat's
// browser (its sidecar, at 127.0.0.1:9222 in a chat): what browser.ts and the recorder speak to is
// the same DevTools protocol. The sidecar's own ways (its relay, its lazy start, its sandbox) are
// the e2e's (SB_BROWSER_E2E_DIR), not these tests'. Its endpoint, for SB_BROWSER_CDP.
func standInBrowser(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command(renderer, "--user-data-dir="+dir, "--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage", "--no-first-run",
		"--remote-debugging-port=0", "about:blank")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	for i := 0; i < 200; i++ {
		f, err := os.Open(filepath.Join(dir, "DevToolsActivePort"))
		if err == nil {
			line, _ := bufio.NewReader(f).ReadString('\n')
			f.Close()
			if p, err := strconv.Atoi(strings.TrimSpace(line)); err == nil && p > 0 {
				return "http://127.0.0.1:" + strconv.Itoa(p)
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the stand-in browser didn't start")
	return ""
}

// The renderer reaches no host (browser-sidecar plan §12.4, spike S6): launched with the chat's
// proxy variables set (as a chat with network has them), a page served by the render's own
// loopback server (motion's way) and a file:// page (graphic's) load, and every request they
// make elsewhere fails without a connection: a public name, a literal address, the chat's egress
// (the proxy the variables name) and another loopback port; a WebSocket is refused like a fetch,
// and a page's RTCPeerConnection sends no STUN datagram (UDP asks no HTTP proxy: without the
// WebRTC policy four arrived, on a machine with a network interface). What it keeps of the chat's
// environment is how pages draw: the user's own font settings (HOME) are the renderer's too.
func TestRenderOffline(t *testing.T) {
	needImage(t, "SB_TEST_RECORD", "node", renderer)
	page := filepath.Join(t.TempDir(), "probe.html")
	os.WriteFile(page, []byte(`<!doctype html><title>file</title>`), 0o644)
	// the user's font settings: an installed family they turned off (the renderer takes a family
	// by its own name only, so an alias would show nothing)
	home := t.TempDir()
	os.MkdirAll(filepath.Join(home, ".config", "fontconfig"), 0o755)
	os.WriteFile(filepath.Join(home, ".config", "fontconfig", "fonts.conf"), []byte(`<?xml version="1.0"?><!DOCTYPE fontconfig SYSTEM "urn:fontconfig:fonts.dtd">
<fontconfig><selectfont><rejectfont><pattern><patelt name="family"><string>Bebas Neue</string></patelt></pattern></rejectfont></selectfont></fontconfig>`), 0o644)
	script := `
import dgram from "node:dgram";
import http from "node:http";
import net from "node:net";
import os from "node:os";
import { openRender } from "./render.ts";
const hits = [];
const logger = () => new Promise((r) => {
  const s = net.createServer((c) => { c.once("data", (d) => hits.push(d.toString("latin1").split("\r\n")[0])); c.on("error", () => {}); c.end("HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n"); });
  s.listen(0, "127.0.0.1", () => r(s.address().port));
});
const egress = await logger(), other = await logger();
for (const k of ["HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "ALL_PROXY"]) process.env[k] = "http://127.0.0.1:" + egress;
let served = 0;
const own = http.createServer((q, s) => { served++; s.writeHead(200, { "content-type": "text/html" }); s.end("<!doctype html><title>own</title>"); });
await new Promise((r) => own.listen(0, "127.0.0.1", r));
const P = own.address().port;
const urls = ["http://example.com/", "https://example.com/", "http://1.1.1.1/", "http://127.0.0.1:" + egress + "/", "http://localhost:" + egress + "/",
  "http://127.0.0.1:" + other + "/", "http://[::1]:" + other + "/", "http://0.0.0.0:" + other + "/"];
const probe = "(async () => { const out = {}; await Promise.all(" + JSON.stringify(urls) + ".map(async (u) => { try { await fetch(u, { mode: 'no-cors', signal: AbortSignal.timeout(4000) }); out[u] = 'answered'; } catch { out[u] = 'refused'; } })); return out; })()";
// a STUN server of the test's own, at this machine's address (WebRTC gathers nothing on loopback alone)
let datagrams = 0;
const udp = dgram.createSocket("udp4").on("message", () => datagrams++);
await new Promise((r) => udp.bind(0, "0.0.0.0", r));
const addr = Object.values(os.networkInterfaces()).flat().find((i) => i && i.family === "IPv4" && !i.internal)?.address ?? "127.0.0.1";
const more = "(async () => { const r = {};" +
  " r.ws = await new Promise((res) => { const w = new WebSocket('ws://127.0.0.1:" + other + "/'); w.onopen = () => res('answered'); w.onerror = () => res('refused'); setTimeout(() => res('no answer'), 4000); });" +
  " const pc = new RTCPeerConnection({ iceServers: [{ urls: 'stun:" + addr + ":" + udp.address().port + "' }] }); pc.createDataChannel('x'); await pc.setLocalDescription(await pc.createOffer()); await new Promise((res) => setTimeout(res, 1500));" +
  " const c = document.createElement('canvas').getContext('2d'); const w = (f) => { c.font = '40px ' + f; return c.measureText('Switchboard 123').width; };" +
  " r.font = [w('\"Bebas Neue\", monospace'), w('monospace'), w('\"Lato\", monospace')]; return r; })()";
const out = {};
for (const [k, url, allowPort] of [["own", "http://127.0.0.1:" + P + "/", P], ["file", "file://` + page + `", 0]]) {
  const p = await openRender(url, { width: 400, height: 300, allowPort });
  out[k] = { title: await p.eval("document.title"), fetch: await p.eval(probe), more: await p.eval(more) };
  await p.close();
}
await new Promise((r) => setTimeout(r, 500));
out.hits = hits;
out.served = served;
out.datagrams = datagrams;
out.stun = addr;
console.log(JSON.stringify(out));
process.exit(0);
`
	cmd := exec.Command("node", "--input-type=module", "-e", script)
	cmd.Dir = "."
	// (the settings are found under HOME: no XDG folder of the test's machine in their place)
	for _, e := range noBrowserEnv(t) {
		if !strings.HasPrefix(e, "XDG_") && !strings.HasPrefix(e, "HOME=") {
			cmd.Env = append(cmd.Env, e)
		}
	}
	cmd.Env = append(cmd.Env, "HOME="+home)
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, b)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	type answers struct {
		Title string
		Fetch map[string]string
		More  struct {
			WS   string
			Font []float64
		}
	}
	var out struct {
		Own, File answers
		Hits      []string
		Served    int
		Datagrams int
		Stun      string
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &out); err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	if out.Own.Title != "own" || out.File.Title != "file" || out.Served < 1 {
		t.Errorf("the render's own pages didn't load: %q %q, served %d", out.Own.Title, out.File.Title, out.Served)
	}
	for k, f := range map[string]map[string]string{"own": out.Own.Fetch, "file": out.File.Fetch} {
		if len(f) != 8 {
			t.Errorf("%s: %d answers: %v", k, len(f), f)
		}
		for u, r := range f {
			if r != "refused" {
				t.Errorf("%s page: %s %s", k, u, r)
			}
		}
	}
	if len(out.Hits) != 0 {
		t.Errorf("the renderer reached: %q", out.Hits)
	}
	for k, p := range map[string]answers{"own": out.Own, "file": out.File} {
		if p.More.WS != "refused" {
			t.Errorf("%s page: a WebSocket to another loopback port: %s", k, p.More.WS)
		}
		if f := p.More.Font; len(f) != 3 || f[0] != f[1] || f[0] == f[2] {
			t.Errorf("%s page: the user's font settings aren't the renderer's: widths %v (the family they turned off, the fallback, another family)", k, f)
		}
	}
	if out.Datagrams != 0 {
		t.Errorf("WebRTC sent %d datagrams past the proxy", out.Datagrams)
	}
	if out.Stun == "127.0.0.1" {
		// (the image's tests usually run without a network: with one, the launch without the
		// policy sent 4 to 6 datagrams)
		t.Log("no network interface but loopback here: WebRTC gathers nothing on it, so the datagram check proved nothing in this run")
	}
}

// The chat image has one browser for agents, the chat's (beside the container), and its own
// renderer off PATH: no Chromium or Chrome an agent's tools would find and start instead
// (browser-sidecar plan D9 c, §12.6). The renderer is there and starts.
func TestImageHasNoBrowserOnPath(t *testing.T) {
	if !chatImage() {
		t.Skip("runs in a container (the chat image)")
	}
	for _, name := range []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable", "chrome", "chrome-headless-shell", "headless_shell"} {
		if p, err := exec.LookPath(name); err == nil {
			t.Errorf("%s is on PATH: %s", name, p)
		}
	}
	b, err := exec.Command(renderer, "--version").CombinedOutput()
	if err != nil || !strings.HasPrefix(string(b), "Google Chrome for Testing ") {
		t.Errorf("the renderer: %v %q", err, b)
	}
}
