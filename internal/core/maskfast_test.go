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
