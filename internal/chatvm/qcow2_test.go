package chatvm

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	qcow2MiB = int64(1) << 20
	qcow2GiB = int64(1) << 30
	qcow2TiB = int64(1) << 40
)

// qcow2ReadImage returns the file's bytes, checked against the fixed layout by
// hard-coded offsets rather than the writer's helpers.
func qcow2ReadImage(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestCreateQcow2(t *testing.T) {
	tests := []struct {
		name          string
		size          int64
		backing       string
		backingFormat string
		l1Size        uint32
	}{
		{"1MiB", qcow2MiB, "", "", 1},
		{"64GiB", 64 * qcow2GiB, "", "", 128},
		{"2TiB", 2 * qcow2TiB, "", "", 4096},
		{"odd size", 64*qcow2GiB + 512, "", "", 129},
		{"raw backing", 64 * qcow2GiB, "/var/lib/images/base.raw", "raw", 128},
		{"qcow2 backing", qcow2MiB, "/var/lib/images/base.qcow2", "qcow2", 1},
		{"long backing", 2 * qcow2TiB, "/" + strings.Repeat("a", 1022), "qcow2", 4096},
	}
	be := binary.BigEndian
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "disk.qcow2")
			if err := CreateQcow2(path, tc.size, tc.backing, tc.backingFormat); err != nil {
				t.Fatal(err)
			}
			st, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if st.Mode().Perm()&^0o600 != 0 {
				t.Errorf("mode %v, want at most 0600", st.Mode().Perm())
			}

			// Round trip.
			size, bits, backing, format, err := Qcow2Info(path)
			if err != nil {
				t.Fatal(err)
			}
			if size != tc.size || bits != 16 || backing != tc.backing || format != tc.backingFormat {
				t.Errorf("Qcow2Info = %d, %d, %q, %q; want %d, 16, %q, %q",
					size, bits, backing, format, tc.size, tc.backing, tc.backingFormat)
			}

			img := qcow2ReadImage(t, path)
			const cs = 65536
			if len(img) != 4*cs {
				t.Fatalf("file length %d, want %d", len(img), 4*cs)
			}

			// Header fields.
			want := []struct {
				off   int
				width int
				val   uint64
			}{
				{0, 4, 0x514649fb},         // magic
				{4, 4, 3},                  // version
				{20, 4, 16},                // cluster_bits
				{24, 8, uint64(tc.size)},   // size
				{32, 4, 0},                 // crypt_method
				{36, 4, uint64(tc.l1Size)}, // l1_size
				{40, 8, 3 * cs},            // l1_table_offset
				{48, 8, 1 * cs},            // refcount_table_offset
				{56, 4, 1},                 // refcount_table_clusters
				{60, 4, 0},                 // nb_snapshots
				{64, 8, 0},                 // snapshots_offset
				{72, 8, 0},                 // incompatible_features
				{80, 8, 0},                 // compatible_features
				{88, 8, 0},                 // autoclear_features
				{96, 4, 4},                 // refcount_order
				{100, 4, 104},              // header_length
			}
			for _, w := range want {
				var got uint64
				if w.width == 4 {
					got = uint64(be.Uint32(img[w.off:]))
				} else {
					got = be.Uint64(img[w.off:])
				}
				if got != w.val {
					t.Errorf("header field at %d = %#x, want %#x", w.off, got, w.val)
				}
			}

			// Extensions at 104, then the backing name right after the end marker.
			off := 104
			if tc.backing != "" {
				if typ, l := be.Uint32(img[off:]), be.Uint32(img[off+4:]); typ != 0xE2792ACA || int(l) != len(tc.backingFormat) {
					t.Errorf("first extension = %#x len %d, want backing format", typ, l)
				}
				if got := string(img[off+8 : off+8+len(tc.backingFormat)]); got != tc.backingFormat {
					t.Errorf("backing format %q", got)
				}
				off += 16 // "raw" and "qcow2" both pad to 8 bytes
			}
			if be.Uint64(img[off:]) != 0 {
				t.Errorf("no end-of-extensions marker at %d", off)
			}
			off += 8
			bo, bl := be.Uint64(img[8:]), be.Uint32(img[16:])
			if tc.backing == "" {
				if bo != 0 || bl != 0 {
					t.Errorf("backing offset/size %d/%d without backing", bo, bl)
				}
			} else {
				if bo != uint64(off) || int(bl) != len(tc.backing) {
					t.Errorf("backing offset/size %d/%d, want %d/%d", bo, bl, off, len(tc.backing))
				}
				if got := string(img[bo : bo+uint64(bl)]); got != tc.backing {
					t.Errorf("backing name %q", got)
				}
				off += len(tc.backing)
			}
			for i := off; i < cs; i++ {
				if img[i] != 0 {
					t.Fatalf("stray byte at %d in the first cluster", i)
				}
			}

			// Refcount table: entry 0 is the block at cluster 2, the rest 0.
			for i := 0; i < cs/8; i++ {
				e := be.Uint64(img[cs+8*i:])
				if (i == 0 && e != 2*cs) || (i != 0 && e != 0) {
					t.Errorf("refcount table entry %d = %#x", i, e)
				}
			}
			// Refcount block: clusters 0..3 at 1, all 32768 others 0.
			for i := 0; i < cs/2; i++ {
				r := be.Uint16(img[2*cs+2*i:])
				if (i < 4 && r != 1) || (i >= 4 && r != 0) {
					t.Errorf("refcount of cluster %d = %d", i, r)
				}
			}
			// L1 table: all zero.
			for i, b := range img[3*cs:] {
				if b != 0 {
					t.Fatalf("L1 table byte %d = %#x, want 0", i, b)
				}
			}
		})
	}
}

func TestCreateQcow2Refusals(t *testing.T) {
	tests := []struct {
		name          string
		size          int64
		backing       string
		backingFormat string
	}{
		{"not a multiple of 512", 64*qcow2GiB + 1, "", ""},
		{"too small", qcow2MiB - 512, "", ""},
		{"zero", 0, "", ""},
		{"negative", -qcow2MiB, "", ""},
		{"too large", 2*qcow2TiB + 512, "", ""},
		{"backing without format", qcow2MiB, "/base.raw", ""},
		{"unknown format", qcow2MiB, "/base.vmdk", "vmdk"},
		{"format without backing", qcow2MiB, "", "raw"},
		{"backing name too long", qcow2MiB, "/" + strings.Repeat("a", 1023), "raw"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "disk.qcow2")
			if err := CreateQcow2(path, tc.size, tc.backing, tc.backingFormat); err == nil {
				t.Fatal("CreateQcow2 succeeded, want an error")
			}
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Errorf("file left behind after a refusal: %v", err)
			}
		})
	}
}

func TestCreateQcow2ExistingPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "disk.qcow2")
	if err := os.WriteFile(path, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CreateQcow2(path, qcow2MiB, "", ""); !errors.Is(err, os.ErrExist) {
		t.Fatalf("CreateQcow2 over an existing file = %v, want os.ErrExist", err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "keep me" {
		t.Errorf("existing file changed: %q, %v", b, err)
	}
}

func TestCreateQcow2MissingDir(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nope", "disk.qcow2")
	if err := CreateQcow2(path, qcow2MiB, "", ""); err == nil {
		t.Fatal("CreateQcow2 in a missing directory succeeded")
	}
}

func TestQcow2InfoRejects(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.qcow2")
	if err := CreateQcow2(good, qcow2MiB, "/base.raw", "raw"); err != nil {
		t.Fatal(err)
	}
	img := qcow2ReadImage(t, good)

	tests := []struct {
		name   string
		mutate func([]byte) []byte
	}{
		{"bad magic", func(b []byte) []byte { b[0] = 'X'; return b }},
		{"version 2", func(b []byte) []byte { binary.BigEndian.PutUint32(b[4:], 2); return b }},
		{"short file", func(b []byte) []byte { return b[:50] }},
		{"bad cluster bits", func(b []byte) []byte { binary.BigEndian.PutUint32(b[20:], 40); return b }},
		{"bad header length", func(b []byte) []byte { binary.BigEndian.PutUint32(b[100:], 99); return b }},
		{"extension too long", func(b []byte) []byte { binary.BigEndian.PutUint32(b[108:], 1<<20); return b }},
		{"backing past cluster", func(b []byte) []byte { binary.BigEndian.PutUint64(b[8:], 65530); return b }},
		{"backing offset wraps", func(b []byte) []byte { binary.BigEndian.PutUint64(b[8:], ^uint64(0)); return b }},
		{"header length past cluster", func(b []byte) []byte { binary.BigEndian.PutUint32(b[100:], 0xFFFFFFF8); return b }},
		{"no end marker", func(b []byte) []byte {
			for i := 104; i+8 <= 65536; i += 8 {
				binary.BigEndian.PutUint32(b[i:], 0x12345678)
				binary.BigEndian.PutUint32(b[i+4:], 0)
			}
			return b
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "bad.qcow2")
			if err := os.WriteFile(path, tc.mutate(append([]byte(nil), img...)), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, _, _, _, err := Qcow2Info(path); err == nil {
				t.Fatal("Qcow2Info accepted a broken image")
			}
		})
	}
}

// TestQcow2WithQemuImg cross-checks the images with QEMU's own tool when it
// happens to be installed.
func TestQcow2WithQemuImg(t *testing.T) {
	qemuImg, err := exec.LookPath("qemu-img")
	if err != nil {
		t.Skip("qemu-img not on PATH")
	}
	dir := t.TempDir()
	raw := filepath.Join(dir, "base.raw")
	if err := os.WriteFile(raw, make([]byte, qcow2MiB), 0o600); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(dir, "base.qcow2")
	if err := CreateQcow2(base, 64*qcow2GiB, "", ""); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name          string
		size          int64
		backing       string
		backingFormat string
	}{
		{"1MiB", qcow2MiB, "", ""},
		{"64GiB", 64 * qcow2GiB, "", ""},
		{"2TiB", 2 * qcow2TiB, "", ""},
		{"raw backing", 64 * qcow2GiB, raw, "raw"},
		{"qcow2 backing", 64 * qcow2GiB, base, "qcow2"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "disk.qcow2")
			if err := CreateQcow2(path, tc.size, tc.backing, tc.backingFormat); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command(qemuImg, "check", "-f", "qcow2", path).CombinedOutput(); err != nil {
				t.Fatalf("qemu-img check: %v\n%s", err, out)
			}
			out, err := exec.Command(qemuImg, "info", "-f", "qcow2", "--output=json", path).Output()
			if err != nil {
				t.Fatalf("qemu-img info: %v", err)
			}
			var info struct {
				Format         string `json:"format"`
				VirtualSize    int64  `json:"virtual-size"`
				ClusterSize    int64  `json:"cluster-size"`
				BackingFile    string `json:"backing-filename"`
				BackingFormat  string `json:"backing-filename-format"`
				FormatSpecific struct {
					Data struct {
						Compat       string `json:"compat"`
						RefcountBits int    `json:"refcount-bits"`
						Corrupt      bool   `json:"corrupt"`
					} `json:"data"`
				} `json:"format-specific"`
			}
			if err := json.Unmarshal(out, &info); err != nil {
				t.Fatalf("qemu-img info output: %v\n%s", err, out)
			}
			d := info.FormatSpecific.Data
			if info.Format != "qcow2" || info.VirtualSize != tc.size || info.ClusterSize != 65536 ||
				info.BackingFile != tc.backing || info.BackingFormat != tc.backingFormat ||
				d.Compat != "1.1" || d.RefcountBits != 16 || d.Corrupt {
				t.Errorf("qemu-img info:\n%s", out)
			}
		})
	}
}
