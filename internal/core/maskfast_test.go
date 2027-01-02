package core

import (
	"bytes"
	"encoding/json"
	"html"
	"math/rand"
	"net/url"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/escaped"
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

// A project's secret is masked in an event however what the tool printed escapes it, and what's
// around it stays as it was.
func TestEventsMaskEscapedSecrets(t *testing.T) {
	secret := `pa"ss\wörd/1+2`
	vals := sortForms(secretForms(secret))
	js := func(s string) string { b, _ := json.Marshal(s); return string(b[1 : len(b)-1]) }
	php := func(s string) string {
		return strings.ReplaceAll(strings.ReplaceAll(js(s), "/", `\/`), "ö", `\u00f6`)
	}
	same := func(s string) string { return s }
	for name, write := range map[string]func(string) string{"plain": same, "json": js, "php": php, "twice": func(s string) string { return js(php(s)) },
		"html": html.EscapeString, "url": url.QueryEscape, "path": url.PathEscape} {
		text := func(x string) string { return "żółw 🐢 100% <b>C:\\new</b> \"" + x + "\" & more\n" }
		raw, _ := json.Marshal(map[string]any{"output": text(write(secret)), "n": 1})
		var got struct{ Output string }
		if err := json.Unmarshal(maskPayload(raw, vals), &got); err != nil || got.Output != text(secretMark) {
			t.Errorf("%s: %q, want %q (%v)", name, got.Output, text(secretMark), err)
		}
	}
	// nothing else changes, and the payload is the same bytes
	raw := json.RawMessage(`{"output":"{\"path\":\"C:\\\\new\",\"q\":\"a%20b &amp; \\u017c\"}", "n":1}`)
	if got := maskPayload(raw, vals); string(got) != string(raw) {
		t.Errorf("%s became %s", raw, got)
	}
}

// The runner's cut through an escaped secret, at any of its bytes: no four characters of it in a
// row are left, and what's around it is.
func TestMaskEscapedAtCuts(t *testing.T) {
	for _, secret := range []string{`Kq'w/lf&r"m+żółw9==`, `Kq%41w&amp;lf\nr"m/x+y`, "Kq;jom😀ekV;urf😀82x", `DOM\new\table\Vu82`} {
		t.Run(secret[:4], func(t *testing.T) { testEscapedCuts(t, secret) })
	}
	vals := secretForms("Kq'w/lf9x")
	vals = append(vals, "postgres://u:p@localhost/test", "my-production")
	for _, s := range []string{"ordinary text\n…(90 more chars)…\nand more of it", "the\n…(90 more chars)…\natest report", "the\n…(90 more chars)…\nections", `a \"b\` + "\n…(90 more chars)…\n" + `n and 017c more`} {
		if got := maskString(s, vals); got != s {
			t.Errorf("%q became %q", s, got)
		}
	}
}

func testEscapedCuts(t *testing.T, secret string) {
	vals := sortForms(secretForms(secret))
	node := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	python := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "ż", `\u017c`, "ó", `\u00f3`, "ł", `\u0142`)
	php := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "/", `\/`, "ż", `\u017c`, "ó", `\u00f3`, "ł", `\u0142`)
	named := strings.NewReplacer("&", "&amp;", "'", "&#39;", `"`, "&quot;", "+", "&plus;", "ó", "&oacute;", "ż", "&#x17c;")
	goJSON := func(s string) string { b, _ := json.Marshal(s); return string(b[1 : len(b)-1]) }
	for name, write := range map[string]func(string) string{"node": node.Replace, "python": python.Replace, "php": php.Replace, "go": goJSON,
		"html": html.EscapeString, "named": named.Replace, "url": url.QueryEscape, "path": url.PathEscape,
		"python in go": func(s string) string { return goJSON(python.Replace(s)) }, "url in html": func(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "%", "&percnt;") }, "html in url": func(s string) string { return url.QueryEscape(named.Replace(s)) },
		"url of json in json": func(s string) string { return url.QueryEscape(node.Replace(node.Replace(s))) },
		"html in php":         func(s string) string { return php.Replace(named.Replace(s)) }} {
		text := write(secret)
		for i := 1; i < len(text); i++ {
			if !utf8.RuneStart(text[i]) {
				continue
			}
			got := maskString("the start: "+text[:i]+"\n…(90 more chars)…\n"+text[i:]+" and the end", vals)
			if !strings.HasPrefix(got, "the start: ") || !strings.HasSuffix(got, " and the end") {
				t.Errorf("%s cut at %d: %q", name, i, got)
			}
			bare := escaped.All(got)
			for r := []rune(escaped.All(secret)); len(r) >= 6; r = r[1:] {
				if part := string(r[:6]); strings.Contains(bare, part) || strings.Contains(bare, strings.ReplaceAll(part, "+", " ")) {
					t.Errorf("%s cut at %d leaves %q: %q", name, i, part, got)
				}
			}
		}
	}
}

func TestScrubEscaped(t *testing.T) {
	token := "ghp_" + strings.Repeat("a1", 18)
	for in, want := range map[string]string{
		`{\"password\":\"hunter22\",\"n\":1}`:       `{\"password\":\"•••\",\"n\":1}`,
		`{\\\"api_key\\\": \\\"hunter22\\\"}`:       `{\\\"api_key\\\": \\\"•••\\\"}`,
		`A=1\n` + token + `\n`:                      `A=1\nghp_•••\n`,
		`{"password": "\nS3cretwolf99"}`:            `{"password": "•••"}`,
		`postgres://app:\tS3cretwolf99@db/x`:        `postgres://app:•••@db/x`,
		`:password =\u003e \"x\"`:                   `:password =\u003e \"x\"`,
		`{\"password\":\"expired\",\"token\":5000}`: `{\"password\":\"expired\",\"token\":5000}`,
	} {
		if got := ScrubSecrets(in); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
}

// The same through the event log: what a chat's tool printed is stored without the secret.
func TestRecordedEventsMaskEscapedSecrets(t *testing.T) {
	a := newAdvisorSetup(t)
	const secret = `Kq+wolf/r"am\1`
	if err := a.e.st.PutSecret(a.p.ID, "DB_PASSWORD", secret, "chat"); err != nil {
		t.Fatal(err)
	}
	inner, _ := json.Marshal(map[string]string{"dsn": secret, "user": "mia"})
	outer, _ := json.Marshal(map[string]string{"body": string(inner)})
	a.e.Emit(a.p.ID, a.own.ID, "tool_call", map[string]any{"id": "1", "input": string(inner), "output": string(outer) + " " + html.EscapeString(secret)}, false)
	evs, err := a.e.st.Events(a.p.ID, a.own.ID, 0, 0)
	if err != nil || len(evs) == 0 {
		t.Fatal(len(evs), err)
	}
	var got struct{ Input, Output string }
	if err := json.Unmarshal(evs[len(evs)-1].Payload, &got); err != nil {
		t.Fatal(err)
	}
	if got.Input != `{"dsn":"•••","user":"mia"}` || got.Output != `{"body":"{\"dsn\":\"•••\",\"user\":\"mia\"}"} •••` {
		t.Errorf("stored %q and %q", got.Input, got.Output)
	}
}

// Encoders that escape what others leave as it is, and a payload without any other sign of one.
func TestMaskUnusualEscapes(t *testing.T) {
	const secret = `ab~c'd&e-wolf_9`
	vals := sortForms(secretForms(secret))
	for _, text := range []string{`ab%7Ec%27d%26e-wolf_9`, `ab~c\'d&e-wolf_9`, `ab~c'd\x26e-wolf_9`, `ab&#126;c&#39;d&amp;e&#45;wolf&#95;9`} {
		raw, _ := json.Marshal(map[string]string{"output": "x " + text + " y"})
		if got := string(maskPayload(raw, vals)); got != `{"output":"x ••• y"}` {
			t.Errorf("%s: %s", text, got)
		}
	}
}
