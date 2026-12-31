package chatdev

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image/jpeg"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
)

// ---------- adb ----------

// fakeADBD answers CNXN and one shell command with out (auth: asks for a key instead).
func fakeADBD(t *testing.T, out string, auth bool) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				if m, err := readADB(c); err != nil || m.cmd != aCNXN {
					return
				}
				if auth {
					writeADB(c, adbMsg{cmd: aAUTH, arg0: 1, data: make([]byte, 20)})
					return
				}
				writeADB(c, adbMsg{cmd: aCNXN, arg0: adbVersion, arg1: adbMaxData, data: []byte("device::\x00")})
				m, err := readADB(c)
				if err != nil || m.cmd != aOPEN || !strings.HasPrefix(string(m.data), "shell:") {
					return
				}
				writeADB(c, adbMsg{cmd: aOKAY, arg0: 9, arg1: m.arg0})
				for i := 0; i < len(out); i += 3 { // (in pieces)
					writeADB(c, adbMsg{cmd: aWRTE, arg0: 9, arg1: m.arg0, data: []byte(out[i:min(i+3, len(out))])})
					if r, err := readADB(c); err != nil || r.cmd != aOKAY {
						return
					}
				}
				writeADB(c, adbMsg{cmd: aCLSE, arg0: 9, arg1: m.arg0})
			}()
		}
	}()
	return ln.Addr().String()
}

func TestADBShell(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := adbShell(ctx, fakeADBD(t, "1\n", false), "getprop sys.boot_completed")
	if err != nil || out != "1\n" {
		t.Fatalf("%q %v", out, err)
	}
	if _, err := adbShell(ctx, fakeADBD(t, "", true), "id"); !errors.Is(err, ErrADBAuth) {
		t.Fatalf("a device asking for a key: %v", err)
	}
}

// ---------- gRPC messages ----------

func TestParseImage(t *testing.T) {
	pix := make([]byte, 2*3*4)
	for i := range pix {
		pix[i] = byte(i)
	}
	var rot []byte
	rot = pbField(rot, 1, 1)
	var format []byte
	format = pbField(format, 1, 1)
	format = append(pbVarint(format, 2<<3|2), byte(len(rot)))
	format = append(format, rot...)
	format = pbField(format, 3, 2)
	format = pbField(format, 4, 3)
	var img []byte
	img = append(pbVarint(img, 1<<3|2), byte(len(format)))
	img = append(img, format...)
	img = append(pbVarint(img, 4<<3|2), byte(len(pix)))
	img = append(img, pix...)
	f, err := parseImage(img)
	if err != nil || f.W != 2 || f.H != 3 || f.Rotation != 1 || !bytes.Equal(f.Pix, pix) {
		t.Fatalf("%+v %v", f, err)
	}
	if _, err := parseImage(img[:len(img)-3]); err == nil {
		t.Fatal("a cut message parsed")
	}
	if !(frame{W: 1, H: 2, Pix: make([]byte, 8)}).uniform() {
		t.Fatal("a one-colour frame isn't uniform")
	}
	if discoveryToken("port.serial=5554\ngrpc.token=YWJj==\ngrpc.port=8554\n") != "YWJj==" {
		t.Fatal("the token lost its padding")
	}
}

// ---------- records and the screen ----------

func TestStreamSize(t *testing.T) {
	for _, c := range []struct{ w, h, ew, eh int }{{720, 1600, 576, 1280}, {1080, 2400, 576, 1280}, {1200, 1920, 800, 1280}, {600, 800, 600, 800}} {
		if w, h := streamSize(c.w, c.h); w != c.ew || h != c.eh {
			t.Errorf("%dx%d: %dx%d, want %dx%d", c.w, c.h, w, h, c.ew, c.eh)
		}
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) records() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := bytes.NewReader(s.b.Bytes())
	var types []byte
	for {
		typ, _, err := ReadRecord(r)
		if err != nil {
			return types
		}
		types = append(types, typ)
	}
}

func TestScreenHub(t *testing.T) {
	var calls atomic.Int32
	var still atomic.Bool
	shot := func(ctx context.Context, w, h int) (frame, error) {
		n := calls.Add(1)
		f := frame{W: w, H: h, Pix: make([]byte, w*h*4)}
		if !still.Load() {
			f.Pix[0] = byte(n) // (a new picture each time)
		}
		return f, nil
	}
	h := newScreenHub(shot, 72, 160)
	h.fast, h.slow, h.still = 50*time.Millisecond, 250*time.Millisecond, 300*time.Millisecond
	if calls.Load() != 0 {
		t.Fatal("captured without a viewer")
	}
	ctx, cancel := context.WithCancel(context.Background())
	var out syncBuf
	done := make(chan error, 1)
	go func() { done <- h.watch(ctx, &out, nil) }()
	for end := time.Now().Add(10 * time.Second); bytes.Count(out.records(), []byte{recFrame}) < 3; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("records %q", out.records())
		}
	}
	if types := out.records(); types[0] != recMeta {
		t.Fatalf("records %q", types)
	}
	// a second viewer shares the capture
	ctx2, cancel2 := context.WithCancel(context.Background())
	var out2 syncBuf
	go h.watch(ctx2, &out2, nil)
	// captures in d at one each every, and two for the edges (by the time passed: a busy computer's sleep is longer)
	most := func(d, every time.Duration) int32 { return int32(d/every) + 2 }
	before, t0 := calls.Load(), time.Now()
	time.Sleep(400 * time.Millisecond)
	if n, d := calls.Load()-before, time.Since(t0); n > most(d, h.fast) {
		t.Fatalf("%d captures in %v with two viewers: the capture isn't shared", n, d)
	}
	cancel2()
	// a still screen: nothing more is sent, and the capture slows
	still.Store(true)
	time.Sleep(h.still + 300*time.Millisecond)
	t0 = time.Now()
	n0, f0 := calls.Load(), bytes.Count(out.records(), []byte{recFrame})
	time.Sleep(time.Second)
	if n, d := calls.Load()-n0, time.Since(t0); n > most(d, h.slow) {
		t.Fatalf("%d captures in %v of a still screen", n, d)
	}
	if f := bytes.Count(out.records(), []byte{recFrame}); f != f0 {
		t.Fatalf("a still screen sent %d frames", f-f0)
	}
	// a viewer joining a still screen gets the picture at once (nothing new is captured)
	ctx4, cancel4 := context.WithCancel(context.Background())
	var out4 syncBuf
	go h.watch(ctx4, &out4, nil)
	// (a still screen sends no frames, so the one that arrives is the newcomer's own)
	for end := time.Now().Add(10 * time.Second); !bytes.Contains(out4.records(), []byte{recFrame}); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("a newcomer on a still screen got %q", out4.records())
		}
	}
	cancel4()
	cancel()
	<-done
	time.Sleep(300 * time.Millisecond)
	n1 := calls.Load()
	time.Sleep(3 * h.slow)
	if calls.Load() != n1 {
		t.Fatal("captured after the last viewer left")
	}
	// the device stops: viewers get E, later ones too
	h.end(stopReq{by: ByIdle, reason: "no adb use for 20 min"})
	var out3 syncBuf
	if err := h.watch(context.Background(), &out3, nil); err != nil || string(out3.records()) != "E" {
		t.Fatalf("after the end: %q %v", out3.records(), err)
	}
}

// Three failed reads end the viewers' streams; a later viewer starts a new capture.
func TestScreenHubFailsAndRetries(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	h := newScreenHub(func(ctx context.Context, w, hh int) (frame, error) {
		if fail.Load() {
			return frame{}, errors.New("no screen")
		}
		return frame{W: w, H: hh, Pix: make([]byte, w*hh*4)}, nil
	}, 72, 160)
	var out syncBuf
	if err := h.watch(context.Background(), &out, nil); err != nil || !bytes.HasSuffix(out.records(), []byte{recEnd}) {
		t.Fatalf("failing: %q %v", out.records(), err)
	}
	fail.Store(false)
	ctx, cancel := context.WithCancel(context.Background())
	var out2 syncBuf
	go h.watch(ctx, &out2, nil)
	time.Sleep(400 * time.Millisecond)
	cancel()
	if r := out2.records(); !bytes.Contains(r, []byte{recFrame}) {
		t.Fatalf("after a failure, a new viewer got %q", r)
	}
}

func TestScreenHubLimit(t *testing.T) {
	h := newScreenHub(func(ctx context.Context, w, hh int) (frame, error) {
		return frame{W: w, H: hh, Pix: make([]byte, w*hh*4)}, nil
	}, 72, 160)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for range maxViewers {
		go h.watch(ctx, io.Discard, nil)
	}
	time.Sleep(200 * time.Millisecond)
	var out syncBuf
	h.watch(ctx, &out, nil)
	if string(out.records()) != "E" {
		t.Fatalf("a fifth viewer got %q", out.records())
	}
}

func TestEncodeJPEG(t *testing.T) {
	f := frame{W: 32, H: 32, Pix: make([]byte, 32*32*4)} // top half red, bottom half blue
	for i := 0; i < len(f.Pix); i += 4 {
		if i < len(f.Pix)/2 {
			f.Pix[i] = 255
		} else {
			f.Pix[i+2] = 255
		}
	}
	b, err := encodeJPEG(f)
	if err != nil {
		t.Fatal(err)
	}
	img, err := jpeg.Decode(bytes.NewReader(b))
	if err != nil || img.Bounds().Dx() != 32 || img.Bounds().Dy() != 32 {
		t.Fatalf("%v %v", img, err)
	}
	if r, _, bl, _ := img.At(2, 2).RGBA(); r < 0xc000 || bl > 0x4000 {
		t.Fatalf("the top isn't red: rows came out flipped (r %x b %x)", r, bl)
	}
}

// ---------- downloads ----------

func TestFetchAndUnpack(t *testing.T) {
	var zb bytes.Buffer
	zw := zip.NewWriter(&zb)
	w, _ := zw.Create("emulator/emulator")
	w.Write([]byte("#!/bin/sh\n"))
	zw.Close()
	body := zb.Bytes()
	sum := sha256.Sum256(body)
	var served atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if served.Add(1) == 1 { // (the first answer stops half way)
			w.Header().Set("Content-Length", itoa(len(body)))
			w.Write(body[:len(body)/2])
			return
		}
		http.ServeContent(w, r, "x.zip", time.Time{}, bytes.NewReader(body))
	}))
	defer srv.Close()
	oldHost := allowedHost
	allowedHost = func(u string) bool { return strings.HasPrefix(u, srv.URL) }
	defer func() { allowedHost = oldHost }()
	dir := t.TempDir()
	a := Archive{URL: srv.URL + "/x.zip", Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}
	zp := filepath.Join(dir, "x.zip")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := fetch(ctx, a, zp, nil); err != nil {
		t.Fatal(err)
	}
	if err := unpack(zp, filepath.Join(dir, "out")); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(dir, "out", "emulator", "emulator")); err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("%v %v", fi, err)
	}
	bad := a
	bad.SHA256 = strings.Repeat("0", 64)
	if err := fetch(ctx, bad, filepath.Join(dir, "y.zip"), nil); !errors.Is(err, ErrChecksum) {
		t.Fatalf("a wrong checksum: %v", err)
	}
	if exists(filepath.Join(dir, "y.zip")) || exists(filepath.Join(dir, "y.zip.part")) {
		t.Fatal("a download that failed its checksum was kept")
	}
	other := a
	other.URL = "https://example.com/x.zip"
	if err := fetch(ctx, other, filepath.Join(dir, "z.zip"), nil); err == nil {
		t.Fatal("downloaded from a host that isn't Google's repository")
	}
}

func TestUnpackRefusesEscapes(t *testing.T) {
	for _, name := range []string{"../evil", "/abs/evil", "a/../../evil"} {
		var zb bytes.Buffer
		zw := zip.NewWriter(&zb)
		w, _ := zw.Create(name)
		w.Write([]byte("x"))
		zw.Close()
		dir := t.TempDir()
		zp := filepath.Join(dir, "x.zip")
		os.WriteFile(zp, zb.Bytes(), 0o644)
		if err := unpack(zp, filepath.Join(dir, "out")); err == nil {
			t.Errorf("%q: unpacked", name)
		}
		if exists(filepath.Join(dir, "evil")) || exists(filepath.Join(dir, "out")) {
			t.Errorf("%q: left files", name)
		}
	}
}

// ---------- the device's files ----------

func TestThinCopy(t *testing.T) {
	base := t.TempDir()
	ad := avdDir(base)
	os.MkdirAll(ad, 0o755)
	for _, d := range thinDisks {
		if err := chatvm.CreateQcow2(filepath.Join(ad, d+".qcow2"), 64<<20, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(ad, "emulator-user.ini"), []byte("x=1\n"), 0o644)
	dev := filepath.Join(t.TempDir(), "dev")
	p, _ := ProfileByID("phone")
	if err := thinCopy(base, "/sbdev/shared/bases/b", dev, "/sbdev/dev", 35, p); err != nil {
		t.Fatal(err)
	}
	for _, d := range thinDisks {
		_, _, backing, format, err := chatvm.Qcow2Info(filepath.Join(avdDir(dev), d))
		if err != nil || backing != "/sbdev/shared/bases/b/avd/dev.avd/"+d+".qcow2" || format != "qcow2" {
			t.Fatalf("%s: %q %q %v", d, backing, format, err)
		}
	}
	ini, _ := os.ReadFile(filepath.Join(dev, "avd", "dev.ini"))
	if !strings.Contains(string(ini), "path=/sbdev/dev/avd/dev.avd") {
		t.Fatalf("dev.ini: %s", ini)
	}
	cfg, _ := os.ReadFile(filepath.Join(avdDir(dev), "config.ini"))
	for _, want := range []string{"hw.lcd.width=720", "image.sysdir.1=system-images/android-35/google_apis/x86_64/", "hw.ramSize=3072", "PlayStore.enabled=false"} {
		if !strings.Contains(string(cfg), want) {
			t.Errorf("config.ini lacks %q", want)
		}
	}
	if sz := dirSize(dev); sz > 4<<20 {
		t.Fatalf("a thin copy takes %d bytes", sz)
	}
}

func TestUnitArgs(t *testing.T) {
	args := strings.Join(systemdUnits{systemd: 257}.unitArgs("sb-dev-x", UnitSpec{User: "sb-chat", Group: "sb-chat", Groups: []string{"kvm"},
		MemoryMax: 7 << 30, CPUQuotaPct: 400, Sysctl: "/usr/sbin/sysctl",
		Hide:  []string{"/d", "/run/sb"},
		Binds: [][2]string{{"/d/dev", "/sbdev/dev"}}, ROBinds: [][2]string{{"/d/shared", "/sbdev/shared"}}}), " ")
	// (the other chats' devices, workspaces, sockets and secrets are the same user's: out of sight)
	for _, want := range []string{"TemporaryFileSystem=/d:ro", "TemporaryFileSystem=/run/sb:ro", "TemporaryFileSystem=/run -p"} {
		if !strings.Contains(args, want) {
			t.Errorf("the unit lacks %q", want)
		}
	}
	for _, want := range []string{"PrivateNetwork=yes", "CapabilityBoundingSet=", "NoNewPrivileges=yes", "DeviceAllow=/dev/kvm rw",
		"DevicePolicy=closed", "KillMode=mixed", "OOMPolicy=continue", "MemorySwapMax=0", "ProtectHome=yes", "ProtectSystem=strict",
		"ExecStartPre=+/usr/sbin/sysctl -q -w net.ipv4.ip_unprivileged_port_start=0", "BindPaths=/d/dev:/sbdev/dev",
		"BindReadOnlyPaths=/d/shared:/sbdev/shared", "SupplementaryGroups=kvm", "User=sb-chat", "OOMScoreAdjust=-1000", "Slice=switchboard.slice",
		"PrivatePIDs=yes"} { // (another device's processes, the same user's: out of sight)
		if !strings.Contains(args, want) {
			t.Errorf("the unit lacks %q", want)
		}
	}
	if strings.Contains(args, "RestrictSUIDSGID") {
		t.Error("RestrictSUIDSGID breaks a fresh device's first boot (spike S4)")
	}
	old := strings.Join(systemdUnits{systemd: 255}.unitArgs("sb-dev-x", UnitSpec{User: "sb-chat", Group: "sb-chat", MemoryMax: 1}), " ")
	if strings.Contains(old, "PrivatePIDs") || !strings.Contains(old, "RestrictNamespaces=yes") {
		t.Errorf("systemd 255 has no PrivatePIDs=, and the device's namespaces stay refused: %s", old)
	}
	user := strings.Join(systemdUnits{user: true, systemd: 257}.unitArgs("sb-dev-x", UnitSpec{MemoryMax: 1}), " ")
	if !strings.HasPrefix(user, "--user") || !strings.Contains(user, "Slice=switchboard.slice") || strings.Contains(user, "User=") || strings.Contains(user, "OOMScoreAdjust") || strings.Contains(user, "TemporaryFileSystem") || strings.Contains(user, "PrivatePIDs") {
		t.Fatalf("a user unit: %s", user)
	}
}

func TestPins(t *testing.T) {
	l := Pins()
	if l.Emulator.Version == "" || len(l.Images) == 0 {
		t.Fatal("no pins")
	}
	if _, ok := l.Image(l.DefaultAPI); !ok {
		t.Fatal("the default API level isn't pinned")
	}
	for _, im := range l.Images {
		if !allowedHost(im.URL) || !strings.Contains(im.URL, "/sys-img/google_apis/x86_64-") {
			t.Errorf("API %d: %s isn't a Google APIs x86_64 image from Google's repository", im.API, im.URL)
		}
	}
	if !allowedHost(l.Emulator.URL) || !allowedHost(l.PlatformTools.URL) {
		t.Error("a pin points outside Google's repository")
	}
}

// listUnits is Units listing names, recording stops (and refusing them, or the list).
type listUnits struct {
	names           []string
	stopped         []string
	listErr, refuse bool
}

func (u *listUnits) Start(context.Context, string, UnitSpec) error { return nil }
func (u *listUnits) Stop(_ context.Context, name string) error {
	if u.refuse {
		return errors.New("access denied")
	}
	u.stopped = append(u.stopped, name)
	return nil
}
func (u *listUnits) Active(context.Context, string) (bool, error) { return false, nil }
func (u *listUnits) List(context.Context) ([]string, error) {
	if u.listErr {
		return nil, errors.New("no user manager")
	}
	return u.names, nil
}
func (u *listUnits) Cgroup(context.Context, string) string { return "" }

// An uninstall stops the folder's device units of both kinds, system and user, and only
// those (another install's prefix is left); a kind it can't list or stop is passed over.
func TestStopUnitsOfBothKinds(t *testing.T) {
	dir := "/var/lib/sb/android"
	sum := sha256.Sum256([]byte(dir))
	pre := unitPrefix + hex.EncodeToString(sum[:3]) + "-"
	other := unitPrefix + "ffffff-tother00001"
	sys := &listUnits{names: []string{pre + "tsys0000001", other}}
	user := &listUnits{names: []string{pre + "tuser000001", pre + "tuser000002"}}
	if n := stopUnitsOf(context.Background(), dir, sys, user); n != 3 {
		t.Fatalf("stopped %d", n)
	}
	if len(sys.stopped) != 1 || sys.stopped[0] != pre+"tsys0000001" || len(user.stopped) != 2 {
		t.Fatalf("system %v, user %v", sys.stopped, user.stopped)
	}
	refused, gone := &listUnits{names: []string{pre + "tsys0000001"}, refuse: true}, &listUnits{listErr: true}
	if n := stopUnitsOf(context.Background(), dir, refused, gone, user); n != 2 {
		t.Fatalf("with a kind refused and one unlisted: %d", n)
	}
}

// Root stopping the units of an install that ran as another user asks that user's manager
// (root's own `--user` is root's, or none under sudo); anyone else, and root for its own
// folder, asks only its own.
func TestStopUnitsOfAnotherUsersManager(t *testing.T) {
	dir := t.TempDir() // (this user's)
	if of := otherOwner(dir, os.Geteuid()); os.Geteuid() != 0 && of != "" {
		t.Fatalf("not root, yet another user's manager: %q", of)
	}
	if os.Getuid() != 0 {
		of := otherOwner(dir, 0) // (as root would see this user's folder)
		if of == "" {
			t.Fatal("root isn't sent to the folder's user")
		}
		if u, err := user.Current(); err == nil && of != u.Username && of != u.Uid {
			t.Fatalf("the folder's user: %q, want %q or %q", of, u.Username, u.Uid)
		}
	}
	if of := otherOwner(filepath.Join(dir, "none"), 0); of != "" {
		t.Fatalf("a folder that isn't there: %q", of)
	}
	if of := otherOwner("/", 0); of != "" {
		t.Fatalf("root's own folder: %q", of)
	}
	for _, c := range []struct {
		u    systemdUnits
		want string
	}{
		{systemdUnits{}, "--no-ask-password stop x.service"},
		{systemdUnits{user: true}, "--no-ask-password --user stop x.service"},
		{systemdUnits{user: true, of: "sb"}, "--no-ask-password --user --machine=sb@.host stop x.service"},
		{systemdUnits{of: "sb"}, "--no-ask-password stop x.service"},
	} {
		if got := strings.Join(c.u.ctlArgs("stop", "x.service"), " "); got != c.want {
			t.Errorf("%+v: %q, want %q", c.u, got, c.want)
		}
	}
}
