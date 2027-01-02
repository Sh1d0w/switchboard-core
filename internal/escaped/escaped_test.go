package escaped

import (
	"strings"
	"testing"
)

// Every byte of a view maps back to where it is in the text, however deep.
func TestViewsMapBack(t *testing.T) {
	s := `a \"b\\\"c\" %C5%BC &amp;lt; \ud83d\ude00 \x41 é \ud83d C:\`
	n := 0
	Views(s, func(v View) {
		n++
		last := 0
		for i := 0; i <= len(v.S); i++ {
			if at := v.Source(i); at < last || at > len(s) {
				t.Fatalf("view %d: byte %d is at %d, after %d", n, i, at, last)
			} else {
				last = at
			}
		}
		if last != len(s) {
			t.Errorf("view %d ends at %d of %d", n, last, len(s))
		}
	})
	var second View
	n = 0
	Views(s, func(v View) {
		if n++; n == 2 {
			second = v
		}
	})
	if want := `a "b\"c" ż &lt; 😀 A é \ud83d C:\`; second.S != want {
		t.Errorf("unescaped once: %s, want %s", second.S, want)
	}
}

func TestMask(t *testing.T) {
	const x = `p/a"s`
	for in, want := range map[string]string{
		`1 p/a"s 2`:                `1 * 2`,
		`1 p\/a\"s 2`:              `1 * 2`,
		`1 p%2Fa%22s p/a&#34;s`:    `1 * *`,
		`1 p/a\\\"s 2\n`:           `1 * 2\n`,
		`1 p&sol;a&QUOT;s 2`:       `1 * 2`,
		`&notit; ?a=1&lt=2`:        `&notit; ?a=1&lt=2`,
		`1 p&#47;a&#x22;s 2 &#59;`: `1 * 2 &#59;`,
		`nothing \"here\" %41`:     `nothing \"here\" %41`,
	} {
		if got := Mask(in, []string{x, ""}, "*"); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
	if got := Replace("abcdef", [][2]int{{3, 5}, {1, 4}}, "*"); got != "a*f" {
		t.Errorf("overlapping: %s", got)
	}
	if !Plain("abc1") || Plain("a~b") || Plain("a b") || Plain(strings.Repeat("a", 3)+"ż") {
		t.Error("Plain")
	}
}

// What a cut costs doesn't grow with the text beside it.
func TestCutWork(t *testing.T) {
	cuts := NewCuts([]string{"Kq'wolf&ram\"x9", "a-plain-secret-1"}, 4)
	for _, x := range []string{"%", "&", `\%`, `\u`, `\`, "%25"} {
		work := func(n int) float64 {
			long := strings.Repeat(x, n)
			return testing.AllocsPerRun(5, func() {
				cuts.End(long)
				cuts.Start(long)
			})
		}
		if short, long := work(4_000), work(400_000); long > short+10 {
			t.Errorf("%q: %v allocations for a short text, %v for a long one", x, short, long)
		}
	}
}
