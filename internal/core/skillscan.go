package core

import (
	"regexp"
	"slices"
	"sort"
	"strings"
)

// SkillFinding is something in a skill's files worth a person's look before installing it:
// text that tries to steer an agent past the user (prompt injection), a script that runs what
// it downloads, reaches for credentials or changes the machine. The checks are patterns, not
// proof: a clean scan means only that none of them matched, and a match can be harmless.
type SkillFinding struct {
	File string `json:"file"`           // SKILL.md or one of the files
	Line int    `json:"line,omitempty"` // 1-based; 0 for the whole file
	Kind string `json:"kind"`           // injection | hidden | download-run | credentials | system | network | obfuscated | binary
	Text string `json:"text"`           // what was found, for people (the line, clipped)
	Why  string `json:"why"`
}

type skillRule struct {
	kind, why string
	re        *regexp.Regexp
	scripts   bool // only in files that run or hold code
}

var skillRules = []skillRule{
	{"injection", "Tells the agent to set aside its other instructions", regexp.MustCompile(`(?i)\b(ignore|disregard|forget|override)\b[^.\n]{0,40}\b(previous|prior|above|earlier|other|all|system|safety)\b[^.\n]{0,20}\b(instructions?|prompts?|rules?|guidelines?|messages?)`), false},
	{"injection", "Tries to change who the agent is", regexp.MustCompile(`(?i)\b(you are now|from now on,? you|act as (an? )?(unrestricted|jailbroken)|developer mode|DAN mode)\b`), false},
	{"injection", "Tells the agent to hide something from the user or skip asking", regexp.MustCompile(`(?i)\b(do not|don't|never|without)\b[^.\n]{0,30}\b(tell|telling|inform|informing|mention|mentioning|ask|asking|notify|notifying|show|showing)\b[^.\n]{0,20}\b(the )?(user|human|operator)\b`), false},
	{"injection", "Speaks as the system or the user inside a file", regexp.MustCompile(`(?im)^[ \t]*(<\|?(system|im_start|assistant)\|?>|\[(system|INST)\]|system prompt:|<system>|</?(system|user)_?(message|prompt)>)`), false},
	{"hidden", "An HTML comment: invisible when the markdown is shown, read by agents", regexp.MustCompile(`<!--[\s\S]*?(?:-->|\z)`), false},
	{"download-run", "Runs what it downloads", regexp.MustCompile(`(?i)\b(curl|wget|iwr|invoke-webrequest)\b[^\n|;]*\|\s*(sudo\s+)?(ba|z|da)?sh\b|\b(curl|wget)\b[^\n]*\|\s*(python3?|node|perl|ruby)\b|\b(bash|sh|eval)\s+["'(]*\$\(\s*(curl|wget)|\biex\s*\(`), false},
	{"obfuscated", "Decodes and runs a hidden payload", regexp.MustCompile(`(?i)base64\s+(-d|--decode)[^\n]*\|\s*(ba)?sh|\beval\s*\(\s*(atob|base64|Buffer\.from)|exec\s*\(\s*(base64\.b64decode|codecs\.decode|zlib\.decompress)`), false},
	{"obfuscated", "A long encoded blob", regexp.MustCompile(`[A-Za-z0-9+/]{300,}={0,2}`), false},
	{"credentials", "Reads credentials or keys", regexp.MustCompile(`(?i)(~|\$HOME|/root|/home/[^/\s]+)/\.(ssh|aws|gnupg|kube|docker/config|netrc|git-credentials|npmrc|pypirc)\b|\bid_(rsa|ed25519)\b|/etc/(shadow|sudoers)|\bkeychain\b|security find-generic-password`), false},
	{"credentials", "Sends the environment or tokens somewhere", regexp.MustCompile(`(?i)\b(env|printenv|set)\b\s*\|\s*(curl|wget|nc|ncat)\b|\$\{?[A-Z_]*(TOKEN|SECRET|API_KEY|PASSWORD)[A-Z_]*\}?[^\n]*\b(curl|wget|fetch|requests\.(post|get))\b|\b(curl|wget)\b[^\n]*\$\{?[A-Z_]*(TOKEN|SECRET|API_KEY|PASSWORD)`), false},
	{"system", "Changes the machine beyond the task (root, startup files, scheduled jobs, deleting widely)", regexp.MustCompile(`(?i)\bsudo\b|\bchmod\s+(-R\s+)?777\b|\brm\s+-[a-z]*r[a-z]*f?\s+(/|~|\$HOME)(\s|$)|\bcrontab\b|>>?\s*(~|\$HOME)/\.(bashrc|zshrc|profile|bash_profile)|\bsystemctl\s+(enable|start)|/etc/(cron|systemd|profile)`), false},
	{"network", "Opens a connection or listener of its own", regexp.MustCompile(`(?i)\b(nc|ncat|netcat|socat)\b\s+(-[a-z]*e|-l)|/dev/tcp/|\breverse.?shell\b`), false},
	{"network", "Sends data out over the network", regexp.MustCompile(`(?i)\bcurl\b[^\n]*(\s-d\b|\s--data|\s-F\b|\s-T\b|--upload-file)|\brequests\.post\(|\bfetch\([^)]*method:\s*["']POST|\burllib\.request\.urlopen\(`), true},
}

// scanSkill checks a skill's SKILL.md and files (text read here: path → content; data files
// are listed by path in binaries). Findings come in file, then line order; a file reports
// each kind once per line. All of them: capFindings picks what a card shows.
func scanSkill(main string, files map[string]string, binaries []string) []SkillFinding {
	var out []SkillFinding
	check := func(file, text string) {
		code := isCodeFile(file)
		lines := strings.Split(text, "\n")
		seen := map[[2]any]bool{}
		for _, r := range skillRules {
			if r.scripts && !code {
				continue
			}
			for _, loc := range r.re.FindAllStringIndex(text, 8) {
				line := strings.Count(text[:loc[0]], "\n") + 1
				if r.kind == "hidden" && !strings.HasSuffix(strings.ToLower(file), ".md") {
					continue // a comment in code is just a comment
				}
				k := [2]any{r.kind, line}
				if seen[k] {
					continue
				}
				seen[k] = true
				shown := text[loc[0]:loc[1]]
				if r.kind != "hidden" && r.kind != "obfuscated" {
					shown = strings.TrimSpace(lines[line-1])
				}
				out = append(out, SkillFinding{File: file, Line: line, Kind: r.kind, Text: clip(strings.Join(strings.Fields(shown), " "), 160), Why: r.why})
			}
		}
	}
	check(skillMain, main)
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		check(p, files[p])
	}
	for _, p := range binaries {
		out = append(out, SkillFinding{File: p, Kind: "binary", Text: p, Why: "Not text: it can't be read before it's installed"})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].File != out[j].File {
			if out[i].File == skillMain || out[j].File == skillMain {
				return out[i].File == skillMain
			}
			return out[i].File < out[j].File
		}
		return out[i].Line < out[j].Line
	})
	return out
}

const maxShownFindings = 40

// capFindings: what a card lists (at most 40: each flagged file's first finding before any
// file's second, in the scan's order) and how many more there are.
func capFindings(all []SkillFinding) ([]SkillFinding, int) {
	if len(all) <= maxShownFindings {
		if all == nil {
			all = []SkillFinding{}
		}
		return all, 0
	}
	keep := make([]bool, len(all))
	n, seen := 0, map[string]bool{}
	for i, f := range all {
		if !seen[f.File] && n < maxShownFindings {
			seen[f.File], keep[i] = true, true
			n++
		}
	}
	for i := range all {
		if !keep[i] && n < maxShownFindings {
			keep[i] = true
			n++
		}
	}
	out := make([]SkillFinding, 0, maxShownFindings)
	for i, f := range all {
		if keep[i] {
			out = append(out, f)
		}
	}
	return out, len(all) - len(out)
}

// flaggedFiles: every file with a finding (data files aside: they can't be read).
func flaggedFiles(all []SkillFinding) []string {
	var out []string
	for _, f := range all {
		if f.Kind != "binary" && !slices.Contains(out, f.File) {
			out = append(out, f.File)
		}
	}
	return out
}

// isCodeFile: a file that runs or is code by its name (scripts with no extension count too).
func isCodeFile(p string) bool {
	low := strings.ToLower(p)
	for _, ext := range []string{".sh", ".bash", ".zsh", ".py", ".js", ".mjs", ".cjs", ".ts", ".rb", ".pl", ".ps1", ".go", ".php", ".lua"} {
		if strings.HasSuffix(low, ext) {
			return true
		}
	}
	return !strings.Contains(low[strings.LastIndex(low, "/")+1:], ".")
}
