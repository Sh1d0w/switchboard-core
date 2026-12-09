package core

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// fakeWork is a small web app's workspace as a working chat's file and shell tools see it in
// TestLiveModel: /work/app, a Vite + React + Tailwind app with a settings drawer behind the
// header's gear button, served on port 8000 by `npm run dev`, its git tree clean; and
// /work/.scratch. The tools answer from it as OpenCode's would, briefly: files list, read and
// grep, writes land and read back, and a few commands print what they would (npm, git, a dev
// server's ready line). Nothing runs: a command it doesn't know succeeds without output.
type fakeWork struct {
	files map[string]string // absolute path → content
	dirs  map[string]bool   // directories with no file in them yet
	cwd   string
}

var fakeAppFiles = map[string]string{
	"package.json": `{
  "name": "acme-app",
  "private": true,
  "version": "0.3.0",
  "type": "module",
  "scripts": {
    "dev": "vite --port 8000",
    "build": "vite build",
    "preview": "vite preview --port 8000"
  },
  "dependencies": {
    "lucide-react": "^0.400.0",
    "react": "^18.3.1",
    "react-dom": "^18.3.1"
  },
  "devDependencies": {
    "@vitejs/plugin-react": "^4.3.1",
    "autoprefixer": "^10.4.20",
    "postcss": "^8.4.41",
    "tailwindcss": "^3.4.10",
    "vite": "^5.4.0"
  }
}
`,
	"package-lock.json": "{\n  \"name\": \"acme-app\",\n  \"lockfileVersion\": 3\n}\n",
	"README.md":         "# Acme\n\nTask lists for small teams.\n\n    npm ci\n    npm run dev   # http://localhost:8000\n",
	"index.html": `<!doctype html>
<html lang="en">
  <head>
    <meta charset="UTF-8" />
    <link rel="icon" href="/logo.svg" />
    <title>Acme</title>
  </head>
  <body>
    <div id="root"></div>
    <script type="module" src="/src/main.jsx"></script>
  </body>
</html>
`,
	"vite.config.js":     "import { defineConfig } from 'vite'\nimport react from '@vitejs/plugin-react'\n\nexport default defineConfig({ plugins: [react()], server: { port: 8000 } })\n",
	"tailwind.config.js": "export default {\n  content: ['./index.html', './src/**/*.{js,jsx}'],\n  theme: { extend: { colors: { brand: { 400: '#f5b83d', 500: '#e8a317' }, ink: '#14151a' }, fontFamily: { display: ['Inter', 'sans-serif'] } } },\n}\n",
	"postcss.config.js":  "export default { plugins: { tailwindcss: {}, autoprefixer: {} } }\n",
	"public/logo.svg":    "<svg xmlns=\"http://www.w3.org/2000/svg\" viewBox=\"0 0 32 32\"><circle cx=\"16\" cy=\"16\" r=\"14\" fill=\"#e8a317\"/></svg>\n",
	"src/index.css":      "@tailwind base;\n@tailwind components;\n@tailwind utilities;\n\nbody { @apply bg-white text-ink font-display; }\n",
	"src/main.jsx": `import React from 'react'
import ReactDOM from 'react-dom/client'
import App from './App.jsx'
import './index.css'

ReactDOM.createRoot(document.getElementById('root')).render(<App />)
`,
	"src/App.jsx": `import { useState } from 'react'
import Header from './components/Header.jsx'
import SettingsDrawer from './components/SettingsDrawer.jsx'
import Pricing from './pages/Pricing.jsx'

export default function App() {
  const [settingsOpen, setSettingsOpen] = useState(false)
  return (
    <>
      <Header onSettings={() => setSettingsOpen(true)} />
      <Pricing />
      <SettingsDrawer open={settingsOpen} onClose={() => setSettingsOpen(false)} />
    </>
  )
}
`,
	"src/components/Header.jsx": `import { Settings } from 'lucide-react'

export default function Header({ onSettings }) {
  return (
    <header className="border-b border-black/5 bg-white">
      <div className="mx-auto flex max-w-5xl items-center justify-between px-8 py-4">
        <img src="/logo.svg" alt="Acme" className="h-8 w-auto" />
        <button id="settings-button" aria-label="Settings" onClick={onSettings} className="rounded-full p-2 hover:bg-black/5">
          <Settings className="size-5" />
        </button>
      </div>
    </header>
  )
}
`,
	"src/components/SettingsDrawer.jsx": `import { X } from 'lucide-react'

// The settings drawer: slides in from the right; Escape, the close button or the backdrop close it.
export default function SettingsDrawer({ open, onClose }) {
  return (
    <div className={open ? 'fixed inset-0 z-40' : 'pointer-events-none fixed inset-0 z-40'} onKeyDown={(e) => e.key === 'Escape' && onClose()}>
      <div className={'absolute inset-0 bg-black/30 transition-opacity ' + (open ? 'opacity-100' : 'opacity-0')} onClick={onClose} data-testid="drawer-backdrop" />
      <aside className={'drawer absolute right-0 top-0 h-full w-80 bg-white p-6 shadow-xl transition-transform ' + (open ? 'open translate-x-0' : 'translate-x-full')} aria-label="Settings">
        <div className="flex items-center justify-between">
          <h2 className="text-lg font-semibold">Settings</h2>
          <button aria-label="Close settings" onClick={onClose}><X className="size-5" /></button>
        </div>
        <label className="mt-6 flex items-center gap-2"><input type="checkbox" /> Email me a weekly summary</label>
      </aside>
    </div>
  )
}
`,
	"src/pages/Pricing.jsx": `const plans = [
  { name: 'Free', price: '$0', features: ['3 lists', '1 member'] },
  { name: 'Team', price: '$8', features: ['Unlimited lists', '10 members', 'Reminders'] },
]

export default function Pricing() {
  return (
    <section className="mx-auto max-w-5xl px-8 py-14">
      <h1 className="font-display text-5xl font-extrabold tracking-tight text-ink">Plans for every team</h1>
      <div className="mt-10 grid grid-cols-2 gap-6">
        {plans.map((p) => (
          <div key={p.name} className="rounded-2xl border border-black/10 p-6">
            <h2 className="text-xl font-semibold">{p.name}</h2>
            <p className="mt-2 text-3xl font-bold">{p.price}<span className="text-base font-normal">/month</span></p>
            <ul className="mt-4 space-y-1">{p.features.map((f) => <li key={f}>{f}</li>)}</ul>
          </div>
        ))}
      </div>
    </section>
  )
}
`,
}

func newFakeWork() *fakeWork {
	w := &fakeWork{files: map[string]string{}, dirs: map[string]bool{"/work/.scratch": true, "/work/app/.git": true}, cwd: "/work"}
	for p, c := range fakeAppFiles {
		w.files["/work/app/"+p] = c
	}
	return w
}

func fakeArg(a map[string]any, k string) string { s, _ := a[k].(string); return s }

// answer is what OpenCode's tool name answers with these arguments.
func (w *fakeWork) answer(tool string, a map[string]any) string {
	switch tool {
	case "shell":
		w.cwd = "/work" // (each call starts a new shell in /work)
		out := w.shell(fakeArg(a, "command"))
		if strings.TrimSpace(out) == "" {
			return "(no output)"
		}
		return out
	case "read":
		return w.read(fakeArg(a, "filePath"))
	case "write":
		p := w.abs(fakeArg(a, "filePath"))
		w.files[p] = fakeArg(a, "content")
		return "Wrote file successfully."
	case "edit":
		p := w.abs(fakeArg(a, "filePath"))
		c, ok := w.files[p]
		if !ok {
			return "Error: File not found: " + p
		}
		old := fakeArg(a, "oldString")
		if old == "" || !strings.Contains(c, old) {
			return "Error: oldString not found in content"
		}
		w.files[p] = strings.Replace(c, old, fakeArg(a, "newString"), 1)
		return "Edit applied successfully."
	case "glob":
		if m := w.glob(fakeArg(a, "pattern")); len(m) > 0 {
			return strings.Join(m, "\n")
		}
		return "No files found"
	case "grep":
		return w.grepTool(fakeArg(a, "pattern"))
	}
	return ""
}

func (w *fakeWork) abs(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return w.cwd
	}
	if strings.HasPrefix(p, "~") {
		p = "/home/sb" + p[1:]
	}
	if !strings.HasPrefix(p, "/") {
		p = path.Join(w.cwd, p)
	}
	return path.Clean(p)
}

func (w *fakeWork) isDir(p string) bool {
	if p == "/" || w.dirs[p] {
		return true
	}
	for f := range w.files {
		if strings.HasPrefix(f, p+"/") {
			return true
		}
	}
	for d := range w.dirs {
		if strings.HasPrefix(d, p+"/") {
			return true
		}
	}
	return false
}

// entries are a directory's names (subdirectories end in /), sorted.
func (w *fakeWork) entries(dir string) []string {
	seen := map[string]bool{}
	add := func(p string) {
		rest, ok := strings.CutPrefix(p, strings.TrimSuffix(dir, "/")+"/")
		if !ok || rest == "" {
			return
		}
		if i := strings.Index(rest, "/"); i >= 0 {
			seen[rest[:i]+"/"] = true
		} else if w.dirs[p] {
			seen[rest+"/"] = true
		} else {
			seen[rest] = true
		}
	}
	for f := range w.files {
		add(f)
	}
	for d := range w.dirs {
		add(d)
	}
	var out []string
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// all are every file and directory under dir, to depth (0: no limit).
func (w *fakeWork) all(dir string, depth int) []string {
	out := []string{dir}
	var walk func(d string, level int)
	walk = func(d string, level int) {
		if depth > 0 && level > depth {
			return
		}
		for _, n := range w.entries(d) {
			p := path.Join(d, strings.TrimSuffix(n, "/"))
			out = append(out, p)
			if strings.HasSuffix(n, "/") && n != ".git/" {
				walk(p, level+1)
			}
		}
	}
	walk(dir, 1)
	return out
}

func (w *fakeWork) read(p string) string {
	p = w.abs(p)
	if c, ok := w.files[p]; ok {
		var b strings.Builder
		for i, l := range strings.Split(strings.TrimSuffix(c, "\n"), "\n") {
			fmt.Fprintf(&b, "%05d| %s\n", i+1, l)
		}
		return b.String()
	}
	if w.isDir(p) {
		return strings.Join(w.entries(p), "\n")
	}
	return "Error: File not found: " + p
}

// globRe is a glob pattern (**, *, ?, {a,b}) as a regular expression over absolute paths.
func (w *fakeWork) globRe(pattern string) *regexp.Regexp {
	pattern = w.abs(pattern)
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(pattern); i++ {
		switch c := pattern[i]; {
		case strings.HasPrefix(pattern[i:], "**/"):
			b.WriteString("(?:.*/)?")
			i += 2
		case strings.HasPrefix(pattern[i:], "**"):
			b.WriteString(".*")
			i++
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?':
			b.WriteString("[^/]")
		case c == '{':
			b.WriteString("(?:")
		case c == '}':
			b.WriteString(")")
		case c == ',' && strings.Contains(pattern[:i], "{"):
			b.WriteString("|")
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return regexp.MustCompile("^$")
	}
	return re
}

func (w *fakeWork) glob(pattern string) []string {
	re := w.globRe(pattern)
	var out []string
	for f := range w.files {
		if re.MatchString(f) {
			out = append(out, f)
		}
	}
	sort.Strings(out)
	return out
}

func grepRe(pattern string, fold bool) *regexp.Regexp {
	if fold {
		pattern = "(?i)" + pattern
	}
	if re, err := regexp.Compile(pattern); err == nil {
		return re
	}
	return regexp.MustCompile(map[bool]string{true: "(?i)", false: ""}[fold] + regexp.QuoteMeta(strings.TrimPrefix(pattern, "(?i)")))
}

func (w *fakeWork) grepTool(pattern string) string {
	re := grepRe(pattern, false)
	var b strings.Builder
	n := 0
	for _, f := range w.glob("/work/**") {
		for i, l := range strings.Split(w.files[f], "\n") {
			if re.MatchString(l) {
				fmt.Fprintf(&b, "%s:\n  Line %d: %s\n", f, i+1, strings.TrimSpace(l))
				n++
			}
		}
	}
	if n == 0 {
		return "No files found"
	}
	return fmt.Sprintf("Found %d matches\n%s", n, b.String())
}

// shellSplit cuts a command line where a new command starts (&&, ||, ;, a newline, & that
// puts one in the background), outside quotes.
func shellSplit(cmd string) []string {
	var out []string
	var cur strings.Builder
	quote := byte(0)
	flush := func() {
		if s := strings.TrimSpace(cur.String()); s != "" {
			out = append(out, s)
		}
		cur.Reset()
	}
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			} else if c == '\\' && quote == '"' && i+1 < len(cmd) {
				cur.WriteByte(c)
				i++
				c = cmd[i]
			}
			cur.WriteByte(c)
		case c == '\'' || c == '"':
			quote = c
			cur.WriteByte(c)
		case c == '\\' && i+1 < len(cmd):
			cur.WriteByte(c)
			cur.WriteByte(cmd[i+1])
			i++
		case c == ';' || c == '\n':
			flush()
		case (c == '&' || c == '|') && i+1 < len(cmd) && cmd[i+1] == c:
			flush()
			i++
		case c == '&' && (i == 0 || cmd[i-1] != '>') && (i+1 >= len(cmd) || cmd[i+1] != '>'):
			flush()
		default:
			cur.WriteByte(c)
		}
	}
	flush()
	return out
}

// shellPipe cuts one command at its pipes, outside quotes.
func shellPipe(cmd string) []string {
	var out []string
	quote, start := byte(0), 0
	for i := 0; i < len(cmd); i++ {
		switch c := cmd[i]; {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case c == '|':
			out = append(out, cmd[start:i])
			start = i + 1
		}
	}
	return append(out, cmd[start:])
}

// shellWords splits a command into words, quotes removed.
func shellWords(cmd string) []string {
	var out []string
	var cur strings.Builder
	in, quote := false, byte(0)
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			} else {
				cur.WriteByte(c)
			}
		case c == '\'' || c == '"':
			quote, in = c, true
		case c == '\\' && i+1 < len(cmd):
			cur.WriteByte(cmd[i+1])
			i++
			in = true
		case c == ' ' || c == '\t':
			if in {
				out = append(out, cur.String())
				cur.Reset()
				in = false
			}
		default:
			cur.WriteByte(c)
			in = true
		}
	}
	if in {
		out = append(out, cur.String())
	}
	return out
}

var shellSubst = regexp.MustCompile(`\$\((?:pwd)\)|\$PWD|\$\{PWD\}`)

// groupRedirect is a group of commands sent to one file: { a; b; } > f
var groupRedirect = regexp.MustCompile(`(^|[^$\w])[{(]([^{}()]*)[})]\s*(>>?)\s*([^\s;&|]+)`)

func (w *fakeWork) shell(cmd string) string {
	cmd = strings.ReplaceAll(cmd, "$?", "0")
	cmd = groupRedirect.ReplaceAllStringFunc(cmd, func(m string) string { // (each command of the group to the file)
		g := groupRedirect.FindStringSubmatch(m)
		var b strings.Builder
		b.WriteString(g[1])
		op := g[3]
		for i, part := range shellSplit(g[2]) {
			if i > 0 {
				b.WriteString("; ")
			}
			b.WriteString(part + " " + op + " " + g[4])
			op = ">>"
		}
		return b.String()
	})
	var out strings.Builder
	for _, seg := range shellSplit(cmd) {
		seg = shellSubst.ReplaceAllString(seg, w.cwd)
		var text string
		for i, part := range shellPipe(seg) {
			words := shellWords(strings.TrimSpace(part))
			target, appendTo := "", false
			var args []string
			for j := 0; j < len(words); j++ {
				x := words[j]
				switch {
				case x == "{" || x == "}" || x == "(" || x == ")" || x == "2>&1" || x == "2>/dev/null" || x == "</dev/null" || x == "<":
					if x == "<" {
						j++
					}
				case x == ">" || x == ">>" || x == "&>" || x == "1>":
					if j+1 < len(words) {
						target, appendTo = words[j+1], x == ">>"
						j++
					}
				case strings.HasPrefix(x, ">>"):
					target, appendTo = x[2:], true
				case strings.HasPrefix(x, ">") || strings.HasPrefix(x, "&>") || strings.HasPrefix(x, "2>"):
					if !strings.HasPrefix(x, "2>") {
						target = strings.TrimLeft(x, "&>")
					}
				default:
					args = append(args, strings.TrimSuffix(strings.TrimPrefix(x, "("), ")"))
				}
			}
			if i == 0 {
				text = w.run(args, "")
			} else {
				text = w.run(args, text)
			}
			if target != "" && target != "/dev/null" {
				p := w.abs(target)
				if appendTo {
					w.files[p] += text
				} else {
					w.files[p] = text
				}
				text = ""
			} else if target == "/dev/null" {
				text = ""
			}
		}
		out.WriteString(text)
	}
	return out.String()
}

// run answers one command; in is what a pipe gives it.
func (w *fakeWork) run(args []string, in string) string {
	for len(args) > 0 { // what only changes how a command runs: a variable, nohup, timeout 30…
		a := args[0]
		if strings.Contains(a, "=") && !strings.HasPrefix(a, "-") && !strings.Contains(a, "/") ||
			a == "setsid" || a == "nohup" || a == "sudo" || a == "exec" || a == "env" || a == "time" || a == "command" {
			args = args[1:]
			continue
		}
		if a == "timeout" && len(args) > 1 {
			args = args[2:]
			for len(args) > 0 && strings.HasPrefix(args[0], "-") {
				args = args[1:]
			}
			continue
		}
		break
	}
	if len(args) == 0 {
		return ""
	}
	name, rest := args[0], args[1:]
	var flags, ops []string
	for _, a := range rest {
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			flags = append(flags, a)
		} else {
			ops = append(ops, a)
		}
	}
	has := func(f string) bool {
		for _, x := range flags {
			if x == f || (!strings.HasPrefix(x, "--") && len(f) == 2 && strings.Contains(x[1:], f[1:])) {
				return true
			}
		}
		return false
	}
	switch name {
	case "cd":
		if len(ops) > 0 && w.isDir(w.abs(ops[0])) {
			w.cwd = w.abs(ops[0])
		}
		return ""
	case "pwd":
		return w.cwd + "\n"
	case "whoami":
		return "sb\n"
	case "true", ":", "sleep", "kill", "wait", "export", "set", "source", ".", "chmod":
		return ""
	case "echo":
		return strings.Join(ops, " ") + "\n"
	case "printf":
		if len(ops) == 0 {
			return ""
		}
		s := strings.ReplaceAll(ops[0], `\n`, "\n")
		for _, a := range ops[1:] {
			s = strings.Replace(s, "%s", a, 1)
		}
		return s
	case "ls":
		if len(ops) == 0 {
			ops = []string{"."}
		}
		var b strings.Builder
		for _, o := range ops {
			p := w.abs(o)
			if _, ok := w.files[p]; ok {
				b.WriteString(o + "\n")
				continue
			}
			if !w.isDir(p) {
				fmt.Fprintf(&b, "ls: cannot access '%s': No such file or directory\n", o)
				continue
			}
			if len(ops) > 1 {
				b.WriteString(o + ":\n")
			}
			names := w.entries(p)
			if has("-a") {
				names = append([]string{"./", "../"}, names...)
			}
			if has("-l") {
				fmt.Fprintf(&b, "total %d\n", 4*len(names))
			}
			for _, n := range names {
				if strings.HasPrefix(n, ".") && !has("-a") && !has("-A") {
					continue
				}
				dir := strings.HasSuffix(n, "/")
				n = strings.TrimSuffix(n, "/")
				if has("-l") {
					size, mode := 4096, "drwxr-xr-x"
					if !dir {
						size, mode = len(w.files[path.Join(p, n)]), "-rw-r--r--"
					}
					fmt.Fprintf(&b, "%s 1 sb sb %6d Dec  9 10:12 %s\n", mode, size, n)
				} else {
					b.WriteString(n + "\n")
				}
			}
		}
		return b.String()
	case "find":
		dir, depth := ".", 0
		if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
			dir = rest[0]
		}
		for i, a := range rest {
			if a == "-maxdepth" && i+1 < len(rest) {
				depth, _ = strconv.Atoi(rest[i+1])
			}
		}
		var nameRe *regexp.Regexp
		for i, a := range rest {
			if (a == "-name" || a == "-iname") && i+1 < len(rest) {
				nameRe = w.globRe("/" + rest[i+1])
			}
		}
		var b strings.Builder
		base := w.abs(dir)
		for _, p := range w.all(base, depth) {
			if strings.Contains(p, "/.git/") {
				continue
			}
			if nameRe != nil && !nameRe.MatchString("/"+path.Base(p)) {
				continue
			}
			b.WriteString(strings.Replace(p, base, strings.TrimSuffix(dir, "/"), 1) + "\n")
		}
		return b.String()
	case "tree":
		var b strings.Builder
		for _, p := range w.all(w.abs(append(ops, ".")[0]), 3) {
			if !strings.Contains(p, "/.git") {
				b.WriteString(p + "\n")
			}
		}
		return b.String()
	case "cat", "head", "tail", "wc", "less", "more", "nl":
		if len(ops) == 0 { // reading the pipe
			return filterText(name, flags, rest, in)
		}
		var b strings.Builder
		for _, o := range ops {
			if regexp.MustCompile(`^\d+$`).MatchString(o) { // (head -n 40)
				continue
			}
			p := w.abs(o)
			c, ok := w.files[p]
			if !ok {
				fmt.Fprintf(&b, "%s: %s: No such file or directory\n", name, o)
				continue
			}
			if name == "wc" {
				fmt.Fprintf(&b, "%s %s\n", strings.TrimSpace(filterText("wc", flags, rest, c)), o)
			} else {
				b.WriteString(filterText(name, flags, rest, c))
			}
		}
		return b.String()
	case "grep", "rg":
		if len(ops) == 0 {
			return ""
		}
		re := grepRe(ops[0], has("-i"))
		if len(ops) == 1 && !has("-r") && !has("-R") && name == "grep" { // a filter
			var b strings.Builder
			for _, l := range strings.Split(in, "\n") {
				if re.MatchString(l) != has("-v") && l != "" {
					b.WriteString(l + "\n")
				}
			}
			return b.String()
		}
		paths := ops[1:]
		if len(paths) == 0 {
			paths = []string{"."}
		}
		var include *regexp.Regexp
		for _, f := range flags {
			if g, ok := strings.CutPrefix(f, "--include="); ok {
				if include == nil {
					include = w.globRe("/" + g)
				} else {
					include = regexp.MustCompile(include.String() + "|" + w.globRe("/"+g).String())
				}
			}
		}
		var b strings.Builder
		for _, o := range paths {
			base := w.abs(o)
			for _, f := range w.glob(base + "/**") {
				if strings.Contains(f, "/node_modules/") || (include != nil && !include.MatchString("/"+path.Base(f))) {
					continue
				}
				shown := strings.Replace(f, base, strings.TrimSuffix(o, "/"), 1)
				for i, l := range strings.Split(w.files[f], "\n") {
					if !re.MatchString(l) {
						continue
					}
					if has("-l") {
						b.WriteString(shown + "\n")
						break
					}
					if has("-n") || name == "rg" {
						fmt.Fprintf(&b, "%s:%d:%s\n", shown, i+1, l)
					} else {
						fmt.Fprintf(&b, "%s:%s\n", shown, l)
					}
				}
			}
		}
		return b.String()
	case "mkdir":
		for _, o := range ops {
			w.dirs[w.abs(o)] = true
		}
		return ""
	case "touch":
		for _, o := range ops {
			if p := w.abs(o); w.files[p] == "" {
				w.files[p] = ""
			}
		}
		return ""
	case "rm":
		for _, o := range ops {
			delete(w.files, w.abs(o))
		}
		return ""
	case "cp", "mv":
		if len(ops) == 2 {
			if c, ok := w.files[w.abs(ops[0])]; ok {
				w.files[w.abs(ops[1])] = c
				if name == "mv" {
					delete(w.files, w.abs(ops[0]))
				}
			}
		}
		return ""
	case "git":
		switch append(ops, "")[0] {
		case "status":
			if has("--short") || has("-s") || has("--porcelain") {
				return ""
			}
			return "On branch main\nYour branch is up to date with 'origin/main'.\n\nnothing to commit, working tree clean\n"
		case "log":
			return "3f2a1c9 Add the settings drawer\n8b7e6d2 Pricing page\n1a2b3c4 First version of the app\n"
		case "branch":
			return "* main\n"
		case "rev-parse":
			return "3f2a1c9e5d7b2a14c0f6e9d8b7a6c5d4e3f2a1b0\n"
		}
		return ""
	case "npm", "pnpm", "yarn", "npx":
		joined := strings.Join(rest, " ")
		switch {
		case strings.HasPrefix(joined, "ci") || strings.HasPrefix(joined, "install") || strings.HasPrefix(joined, "i ") || joined == "i":
			w.dirs["/work/app/node_modules"] = true
			return "\nadded 142 packages, and audited 143 packages in 4s\n\nfound 0 vulnerabilities\n"
		case strings.Contains(joined, "run dev") || joined == "dev" || strings.HasPrefix(joined, "vite"):
			return "\n> acme-app@0.3.0 dev\n> vite --port 8000\n\n  VITE v5.4.0  ready in 312 ms\n\n  ➜  Local:   http://localhost:8000/\n"
		case strings.Contains(joined, "run build"):
			return "\n> acme-app@0.3.0 build\n> vite build\n\nvite v5.4.0 building for production...\n✓ 34 modules transformed.\n✓ built in 1.21s\n"
		case strings.HasPrefix(joined, "-v") || strings.HasPrefix(joined, "--version"):
			return "10.8.2\n"
		}
		return ""
	case "node":
		if has("-v") || has("--version") {
			return "v22.11.0\n"
		}
		return ""
	case "which":
		var b strings.Builder
		for _, o := range ops {
			b.WriteString("/usr/bin/" + o + "\n")
		}
		return b.String()
	case "curl", "wget":
		return w.files["/work/app/index.html"]
	case "ss", "netstat", "lsof":
		return "LISTEN 0 511 *:8000 *:* users:((\"node\",pid=2213,fd=21))\n"
	case "ps", "pgrep":
		return "2213 node /work/app/node_modules/.bin/vite --port 8000\n"
	}
	return ""
}

// filterText is head, tail, wc or cat over text.
func filterText(name string, flags, rest []string, text string) string {
	lines := strings.SplitAfter(text, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	n := 10
	for i, a := range rest {
		if a == "-n" && i+1 < len(rest) {
			n, _ = strconv.Atoi(rest[i+1])
		} else if v, err := strconv.Atoi(strings.TrimPrefix(a, "-")); err == nil && strings.HasPrefix(a, "-") {
			n = v
		}
	}
	n = max(n, 0)
	switch name {
	case "head":
		return strings.Join(lines[:min(n, len(lines))], "")
	case "tail":
		return strings.Join(lines[max(0, len(lines)-n):], "")
	case "wc":
		for _, f := range flags {
			switch f {
			case "-l":
				return fmt.Sprintf("%d\n", len(lines))
			case "-c":
				return fmt.Sprintf("%d\n", len(text))
			}
		}
		return fmt.Sprintf("%d %d %d\n", len(lines), len(strings.Fields(text)), len(text))
	}
	return text
}
