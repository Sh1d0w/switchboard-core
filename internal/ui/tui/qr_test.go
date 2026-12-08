package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The vectors in testdata/qr are libqrencode 4.1.1's output (generated once with
// `qrencode -8 -l L -m 0 -t ASCII`, ## as 1): versions 1 to 10, byte mode, level L. An
// encoder may pick another mask than qrencode's and still be right, so the test reads
// qrencode's mask from its format bits, makes ours with that mask, and compares every module.
// It also checks the version and that our own mask choice gives a well-formed code.
func TestQRMatchesQrencode(t *testing.T) {
	files, _ := filepath.Glob("testdata/qr/*.matrix")
	if len(files) < 10 {
		t.Fatalf("want vectors for versions 1-10, have %d", len(files))
	}
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".matrix")
		t.Run(name, func(t *testing.T) {
			text, err := os.ReadFile(strings.TrimSuffix(f, ".matrix") + ".txt")
			if err != nil {
				t.Fatal(err)
			}
			want := readMatrix(t, f)
			mask := formatMask(t, want)
			q, err := EncodeQR(text, mask)
			if err != nil {
				t.Fatal(err)
			}
			if len(q.Modules) != len(want) {
				t.Fatalf("size %d, qrencode's %d", len(q.Modules), len(want))
			}
			if wantV := (len(want) - 17) / 4; q.Version != wantV || name != "v"+itoa(wantV) {
				t.Fatalf("version %d, want %d (%s)", q.Version, wantV, name)
			}
			diff := 0
			for r := range want {
				for c := range want {
					if q.Modules[r][c] != want[r][c] {
						diff++
					}
				}
			}
			if diff != 0 {
				t.Fatalf("%d modules differ from qrencode's (mask %d)\nours:\n%s\nqrencode:\n%s", diff, mask, dump(q.Modules), dump(want))
			}
			// our own choice of mask: format bits that decode to it
			own, _ := EncodeQR(text, -1)
			if got := formatMask(t, own.Modules); got != own.Mask {
				t.Fatalf("own mask %d, format bits say %d", own.Mask, got)
			}
		})
	}
}

func TestQRTooLong(t *testing.T) {
	if _, err := EncodeQR([]byte(strings.Repeat("x", 272)), -1); err != ErrTooLong {
		t.Fatalf("272 bytes: %v, want ErrTooLong", err)
	}
	q, err := EncodeQR([]byte(strings.Repeat("x", 271)), -1)
	if err != nil || q.Version != 10 {
		t.Fatalf("271 bytes: version %v, %v", q, err)
	}
}

func TestQRHalfBlocks(t *testing.T) {
	q, _ := EncodeQR([]byte("HELLO"), -1)
	lines := q.HalfBlocks(2, true)
	if len(lines) != (21+4+1)/2 {
		t.Fatalf("%d lines", len(lines))
	}
	for _, l := range lines {
		if n := len([]rune(l)); n != 25 {
			t.Fatalf("line of %d columns: %q", n, l)
		}
	}
	// light on dark: the quiet zone is drawn ink, the finder's dark corner isn't
	if !strings.HasPrefix(lines[0], "██") || lines[1][len("██"):len("██")+len("▄")] == "█" {
		t.Fatalf("quiet zone / finder drawn wrong:\n%s", strings.Join(lines, "\n"))
	}
}

func readMatrix(t *testing.T, path string) [][]bool {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m [][]bool
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		row := make([]bool, len(l))
		for i, c := range l {
			row[i] = c == '1'
		}
		m = append(m, row)
	}
	for _, r := range m {
		if len(r) != len(m) {
			t.Fatalf("%s isn't square", path)
		}
	}
	return m
}

// formatMask reads the mask from a code's first copy of its format bits (level L checked).
func formatMask(t *testing.T, m [][]bool) int {
	t.Helper()
	bits := 0
	get := func(r, c int) int {
		if m[r][c] {
			return 1
		}
		return 0
	}
	for i := 0; i <= 5; i++ {
		bits |= get(i, 8) << i
	}
	bits |= get(7, 8) << 6
	bits |= get(8, 8) << 7
	bits |= get(8, 7) << 8
	for i := 9; i < 15; i++ {
		bits |= get(8, 14-i) << i
	}
	data := (bits ^ 0x5412) >> 10
	if data>>3 != 0b01 {
		t.Fatalf("format bits %015b: not level L", bits)
	}
	return data & 7
}

func dump(m [][]bool) string {
	var b strings.Builder
	for _, r := range m {
		for _, d := range r {
			if d {
				b.WriteString("██")
			} else {
				b.WriteString("  ")
			}
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func itoa(n int) string {
	if n < 10 {
		return string(rune('0' + n))
	}
	return itoa(n/10) + string(rune('0'+n%10))
}
