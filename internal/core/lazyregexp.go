package core

import (
	"regexp"
	"sync"
)

// lazyRegexp is a package-level regular expression compiled when first used, not at start:
// core has well over a hundred, and compiling them all took most of every swbctl command's
// start (5 ms, 5 MB). TestLazyRegexpsCompile compiles every one, so a bad one fails a test,
// not a user's first use.
type lazyRE struct {
	expr string
	once sync.Once
	re   *regexp.Regexp
}

var allLazyRegexps []*lazyRE

func lazyRegexp(expr string) *lazyRE {
	l := &lazyRE{expr: expr}
	allLazyRegexps = append(allLazyRegexps, l)
	return l
}

func (l *lazyRE) get() *regexp.Regexp {
	l.once.Do(func() { l.re = regexp.MustCompile(l.expr) })
	return l.re
}

// (the methods core uses, as regexp.Regexp's)

func (l *lazyRE) MatchString(s string) bool              { return l.get().MatchString(s) }
func (l *lazyRE) FindString(s string) string             { return l.get().FindString(s) }
func (l *lazyRE) FindStringSubmatch(s string) []string   { return l.get().FindStringSubmatch(s) }
func (l *lazyRE) FindStringSubmatchIndex(s string) []int { return l.get().FindStringSubmatchIndex(s) }
func (l *lazyRE) FindSubmatch(b []byte) [][]byte         { return l.get().FindSubmatch(b) }
func (l *lazyRE) FindAllString(s string, n int) []string { return l.get().FindAllString(s, n) }
func (l *lazyRE) FindAllStringIndex(s string, n int) [][]int {
	return l.get().FindAllStringIndex(s, n)
}
func (l *lazyRE) FindAllStringSubmatch(s string, n int) [][]string {
	return l.get().FindAllStringSubmatch(s, n)
}
func (l *lazyRE) FindAllStringSubmatchIndex(s string, n int) [][]int {
	return l.get().FindAllStringSubmatchIndex(s, n)
}
func (l *lazyRE) FindAllSubmatchIndex(b []byte, n int) [][]int {
	return l.get().FindAllSubmatchIndex(b, n)
}
func (l *lazyRE) ReplaceAllString(src, repl string) string {
	return l.get().ReplaceAllString(src, repl)
}
func (l *lazyRE) ReplaceAllStringFunc(src string, f func(string) string) string {
	return l.get().ReplaceAllStringFunc(src, f)
}
func (l *lazyRE) Split(s string, n int) []string { return l.get().Split(s, n) }
