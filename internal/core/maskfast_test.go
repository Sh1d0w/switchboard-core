package core

import (
	"bytes"
	"encoding/json"
	"math/rand"
	"strings"
	"testing"
)

// maskMayMatch never says no where decoding finds a value: payloads with the values written
// every way JSON can write them (escaped or not, HTML-escaped, an escaped slash, a letter as
// a u-escape, as a key) mask the same with it as by decoding every one.
func TestMaskSkipsOnlyWhatCantMatch(t *testing.T) {
	plain := []string{"hunter2-secret/x+y", "line-of-a-key-file-0123", "ünïcode-sécret"}
	odd := []string{`quo"ted-secret`, "tab\tsecret", `back\slash-secret`}
	esc := "\\" // (one backslash: JSON escapes are built from it)
	writers := []func(string) []byte{
		func(s string) []byte { b, _ := json.Marshal(map[string]any{"text": s, "n": 1}); return b },
		func(s string) []byte {
			var buf bytes.Buffer
			enc := json.NewEncoder(&buf)
			enc.SetEscapeHTML(false)
			_ = enc.Encode([]any{s, map[string]string{"k": s}})
			return bytes.TrimSpace(buf.Bytes())
		},
		func(s string) []byte {
			b, _ := json.Marshal(s)
			return bytes.ReplaceAll(b, []byte("/"), []byte(esc+"/"))
		},
		func(s string) []byte {
			b, _ := json.Marshal(s)
			return bytes.ReplaceAll(b, []byte("e"), []byte(esc+"u0065"))
		},
		func(s string) []byte { b, _ := json.Marshal(map[string]string{s: "key, not value"}); return b },
	}
	r := rand.New(rand.NewSource(3))
	for _, vals := range [][]string{plain, append(append([]string{}, plain...), odd...)} {
		pieces := []string{"ordinary text ", "<b>&amp;</b>", "\n", `"`, esc, "/", "é", "\xe2\x80\xa8", "\x01"}
		pieces = append(append(pieces, vals...), odd...)
		skipped := 0
		for i := 0; i < 5000; i++ {
			var sb strings.Builder
			for n := r.Intn(6); n >= 0; n-- {
				sb.WriteString(pieces[r.Intn(len(pieces))])
			}
			raw := writers[r.Intn(len(writers))](sb.String())
			full := maskJSON(raw, vals)
			if !maskMayMatch(raw, vals) {
				skipped++
				if !bytes.Equal(full, raw) {
					t.Fatalf("skipped a payload decoding masks:\n%s\n%s", raw, full)
				}
			}
		}
		if len(vals) == len(plain) && skipped == 0 {
			t.Fatal("never skipped")
		}
		t.Logf("%d values: skipped %d of 5000", len(vals), skipped)
	}
}

// A secret the record's cut runs through (runner/toolcall.ts recordOutput) is in the payload
// only in part, either side of the mark: those parts are masked too; text that merely sits
// by a mark is not.
func TestMaskAtCuts(t *testing.T) {
	const secret = "value-of-the-project-secret"
	vals := []string{secret}
	cases := []struct{ in, want string }{
		{"key=value-of-the\n…(500 more chars)…\n-project-secret done", "key=•••\n…(500 more chars)…\n••• done"},
		{"tail value-of-t\n…(9 more chars)", "tail •••\n…(9 more chars)"},
		{"plain text\n…(500 more chars)…\nmore text", "plain text\n…(500 more chars)…\nmore text"},
		{"ends with val\n…(5 more chars)", "ends with val\n…(5 more chars)"}, // (under minCutPart)
	}
	for _, c := range cases {
		raw, _ := json.Marshal(map[string]any{"output": c.in})
		var got map[string]string
		if err := json.Unmarshal(maskJSON(raw, vals), &got); err != nil {
			t.Fatal(err)
		}
		if got["output"] != c.want {
			t.Errorf("%q: got %q, want %q", c.in, got["output"], c.want)
		}
	}
}
