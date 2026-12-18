package sidecar

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The address line's addresses: http and https with a host, nothing else; never a user or a
// password; written again by the parser.
func TestInputURL(t *testing.T) {
	for in, want := range map[string]string{
		"http://x.test/":             "http://x.test/",
		"HTTPS://x.test/a?b=1#c":     "https://x.test/a?b=1#c",
		"http://[::1]:8080/":         "http://[::1]:8080/",
		"https://x.test:8443/a%20b":  "https://x.test:8443/a%20b",
		"https://xn--bcher-kva.test": "https://xn--bcher-kva.test",
	} {
		if got, ok := InputURL(in); !ok || got != want {
			t.Errorf("%q: %q %v, want %q", in, got, ok, want)
		}
	}
	for _, bad := range []string{
		"", "x.test", "//x.test/", "/a", "https:x.test", "http:///a", "http://:80/", "https://",
		"javascript:alert(1)", "JavaScript://x.test/%0aalert(1)", "data:text/html,<script>1</script>",
		"file:///etc/passwd", "chrome://settings", "chrome-extension://abc/x.html", "view-source:https://x.test/",
		"about:blank", "blob:https://x.test/1", "ws://x.test/", "ftp://x.test/", "devtools://devtools/x",
		"https://user:pw@x.test/", "https://user@x.test/", "https://:pw@x.test/", "https://@x.test/",
		" https://x.test/", "https://x.test/\n", "https://x.test/\x00", "https://x.test\\@evil.test/",
		"https://x.test/" + strings.Repeat("a", InputURLMax),
	} {
		if got, ok := InputURL(bad); ok {
			t.Errorf("%q: taken as %q", bad, got)
		}
	}
}

// A message's events: every field of its type checked, coordinates and wheel clamped, a
// message refused whole for one bad event, and only the fields of each type written again.
func TestParseInput(t *testing.T) {
	for name, bad := range map[string]string{
		"nothing":             ``,
		"not a list":          `{"type":"move","x":1,"y":1}`,
		"an empty list":       `[]`,
		"a null":              `[null]`,
		"no type":             `[{"x":1,"y":1}]`,
		"a type in caps":      `[{"type":"MOVE","x":1,"y":1}]`,
		"no y":                `[{"type":"move","x":1}]`,
		"a text x":            `[{"type":"move","x":"1","y":1}]`,
		"an x past a float":   `[{"type":"move","x":1e999,"y":1}]`,
		"mods 16":             `[{"type":"move","x":1,"y":1,"mods":16}]`,
		"mods -1":             `[{"type":"move","x":1,"y":1,"mods":-1}]`,
		"mods 1.5":            `[{"type":"move","x":1,"y":1,"mods":1.5}]`,
		"count 0":             `[{"type":"down","x":1,"y":1,"button":"left","count":0}]`,
		"count 4":             `[{"type":"down","x":1,"y":1,"button":"left","count":4}]`,
		"a count past an int": `[{"type":"down","x":1,"y":1,"button":"left","count":99999999999999999999}]`,
		"a fourth button":     `[{"type":"up","x":1,"y":1,"button":"back"}]`,
		"a wheel past float":  `[{"type":"wheel","x":1,"y":1,"dx":1e999,"dy":0}]`,
		"a key off the table": `[{"type":"key","down":true,"code":"PrintScreen"}]`,
		"a key without down":  `[{"type":"key","code":"KeyA","key":"a"}]`,
		"two characters":      `[{"type":"key","down":true,"code":"KeyA","key":"ab"}]`,
		"a control character": `[{"type":"key","down":true,"code":"KeyA","key":"\u0001"}]`,
		"no character":        `[{"type":"key","down":true,"code":"KeyA"}]`,
		"no text":             `[{"type":"text"}]`,
		"empty text":          `[{"type":"text","text":""}]`,
		"a NUL in text":       `[{"type":"text","text":"a\u0000b"}]`,
		"text past 16 KB":     `[{"type":"text","text":"` + strings.Repeat("a", InputTextMax+1) + `"}]`,
		"six fingers":         `[{"type":"touch","phase":"start","points":[{"id":0,"x":1,"y":1},{"id":1,"x":1,"y":1},{"id":2,"x":1,"y":1},{"id":3,"x":1,"y":1},{"id":4,"x":1,"y":1},{"id":5,"x":1,"y":1}]}]`,
		"no finger":           `[{"type":"touch","phase":"start","points":[]}]`,
		"a finger twice":      `[{"type":"touch","phase":"move","points":[{"id":1,"x":1,"y":1},{"id":1,"x":2,"y":2}]}]`,
		"finger 32":           `[{"type":"touch","phase":"start","points":[{"id":32,"x":1,"y":1}]}]`,
		"finger -1":           `[{"type":"touch","phase":"start","points":[{"id":-1,"x":1,"y":1}]}]`,
		"finger 1.5":          `[{"type":"touch","phase":"start","points":[{"id":1.5,"x":1,"y":1}]}]`,
		"a finger past int":   `[{"type":"touch","phase":"start","points":[{"id":1e300,"x":1,"y":1}]}]`,
		"a finger without y":  `[{"type":"touch","phase":"start","points":[{"id":1,"x":1}]}]`,
		"a phase":             `[{"type":"touch","phase":"hover","points":[{"id":1,"x":1,"y":1}]}]`,
		"nav elsewhere":       `[{"type":"nav","to":"home"}]`,
		"go javascript":       `[{"type":"go","url":"javascript:alert(1)"}]`,
		"go with a password":  `[{"type":"go","url":"https://u:p@x.test/"}]`,
		"go nowhere":          `[{"type":"go"}]`,
		"a dialog unanswered": `[{"type":"dialog","text":"x"}]`,
		"a long answer":       `[{"type":"dialog","accept":true,"text":"` + strings.Repeat("a", InputAnswerMax+1) + `"}]`,
		"one bad among good":  `[{"type":"move","x":1,"y":1},{"type":"teleport"},{"type":"move","x":2,"y":2}]`,
		"65 events":           `[` + strings.Repeat(`{"type":"nav","to":"back"},`, 64) + `{"type":"nav","to":"back"}]`,
	} {
		if evs, _, err := ParseInput([]byte(bad)); err != ErrInput || evs != nil {
			t.Errorf("%s: taken (%v, %d events)", name, err, len(evs))
		}
	}
	evs, text, err := ParseInput([]byte(`[
		{"type":"move","x":-5,"y":1e9,"mods":9,"button":"left","text":"secret","url":"javascript:x","extra":1},
		{"type":"wheel","x":1,"y":1,"dx":-1e9,"dy":1e9},
		{"type":"down","x":1,"y":1,"button":"right","code":"KeyA"},
		{"type":"key","down":false,"code":"KeyA","key":"ä","repeat":true,"mods":8},
		{"type":"key","down":true,"code":"Enter","key":"<script>"},
		{"type":"text","text":"héllo","paste":true,"mods":15,"x":3},
		{"type":"touch","phase":"move","points":[{"id":31,"x":-1,"y":99999,"force":9}],"mods":3},
		{"type":"touch","phase":"end","points":[{"id":1,"x":1,"y":1}]},
		{"type":"go","url":"HTTPS://x.test/a","mods":1},
		{"type":"dialog","accept":false,"text":"ok","url":"https://y.test/"}]`))
	if err != nil || len(evs) != 10 {
		t.Fatalf("a good message: %v, %d events", err, len(evs))
	}
	if want := len("ä") + len("héllo") + len("ok"); text != want {
		t.Errorf("text counted %d, want %d", text, want)
	}
	got := string(EncodeInput(InputMsg{M: 4, Events: evs}))
	want := `{"m":4,"events":[` +
		`{"type":"move","x":0,"y":32768,"mods":9},` +
		`{"type":"wheel","x":1,"y":1,"dx":-10000,"dy":10000},` +
		`{"type":"down","x":1,"y":1,"button":"right","count":1},` +
		`{"type":"key","mods":8,"code":"KeyA","key":"ä","down":false},` +
		`{"type":"key","code":"Enter","key":"Enter","down":true},` +
		`{"type":"text","text":"héllo","paste":true},` +
		`{"type":"touch","phase":"move","points":[{"id":31,"x":0,"y":32768}]},` +
		`{"type":"touch","phase":"end"},` +
		`{"type":"go","url":"https://x.test/a"},` +
		`{"type":"dialog","text":"ok","accept":false}]}`
	if got != want {
		t.Errorf("written again as\n%s\nwant\n%s", got, want)
	}
	// what the plane writes is read again beside the browser as the same events (a key's
	// release and a dialog's Cancel included)
	var raw struct{ Events json.RawMessage }
	if err := json.Unmarshal([]byte(got), &raw); err != nil {
		t.Fatal(err)
	}
	evs2, text2, err := ParseInput(raw.Events)
	if err != nil || text2 != text || !reflect.DeepEqual(evs2, evs) {
		t.Errorf("read again: %v, text %d (want %d), the same events: %v", err, text2, text, reflect.DeepEqual(evs2, evs))
	}
	for code, def := range InputKeys {
		if def.VK < 8 || def.VK > 255 || def.Location < 0 || def.Location > 2 || (def.Mod != 0) != (def.Location != 0) {
			t.Errorf("the key table's %s: %+v", code, def)
		}
	}
}

// The two budgets: 60 messages a second (a second's worth at once), 256 KB of text a minute.
func TestInputBudgets(t *testing.T) {
	now := time.Unix(1000, 0)
	r := NewRate(now)
	for i := range InputRate {
		if !r.Take(now) {
			t.Fatalf("message %d of a second's worth refused", i+1)
		}
	}
	if r.Take(now) {
		t.Fatal("a 61st message in the same instant")
	}
	now = now.Add(500 * time.Millisecond)
	n := 0
	for r.Take(now) {
		n++
	}
	if n != InputRate/2 {
		t.Errorf("after half a second: %d more, want %d", n, InputRate/2)
	}
	now = now.Add(time.Hour)
	n = 0
	for r.Take(now) {
		n++
	}
	if n != InputRate {
		t.Errorf("after an hour: %d at once, want %d", n, InputRate)
	}

	b := NewTextBudget(now)
	if !b.Take(now, InputTextPerMin) || b.Take(now, 1) {
		t.Fatal("the minute's text: all of it, and not a byte more")
	}
	if !b.Take(now, 0) {
		t.Error("a message without text refused past the budget")
	}
	now = now.Add(30 * time.Second)
	if b.Take(now, InputTextPerMin/2+1024) {
		t.Error("more than half the budget after half a minute")
	}
	if !b.Take(now, InputTextPerMin/2) {
		t.Error("half the budget after half a minute refused (a refusal took from it)")
	}
}
