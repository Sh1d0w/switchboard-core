package core

import "testing"

// Every package-level regular expression compiles (they're compiled on first use).
func TestLazyRegexpsCompile(t *testing.T) {
	if len(allLazyRegexps) < 100 {
		t.Fatalf("only %d lazy regexps registered", len(allLazyRegexps))
	}
	for _, l := range allLazyRegexps {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("%q: %v", l.expr, r)
				}
			}()
			l.get()
		}()
	}
}
