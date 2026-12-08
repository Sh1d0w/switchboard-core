package setup

import (
	"bufio"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// SSHHosts are the host names in ~/.ssh/config (and the files it includes), without
// patterns: offered as SSH targets.
func SSHHosts(home string) []string {
	seen := map[string]bool{}
	var hosts []string
	var read func(path string, depth int)
	read = func(path string, depth int) {
		if depth > 4 {
			return
		}
		f, err := os.Open(path)
		if err != nil {
			return
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fields := strings.Fields(strings.ReplaceAll(sc.Text(), "=", " "))
			if len(fields) < 2 || strings.HasPrefix(fields[0], "#") {
				continue
			}
			switch strings.ToLower(fields[0]) {
			case "host":
				for _, h := range fields[1:] {
					if strings.HasPrefix(h, "#") {
						break
					}
					if strings.ContainsAny(h, "*?!") || seen[h] || ValidateTarget(h) != nil {
						continue
					}
					seen[h] = true
					hosts = append(hosts, h)
				}
			case "include":
				for _, pat := range fields[1:] {
					if strings.HasPrefix(pat, "~/") {
						pat = filepath.Join(home, pat[2:])
					} else if !filepath.IsAbs(pat) {
						pat = filepath.Join(home, ".ssh", pat)
					}
					matches, _ := filepath.Glob(pat)
					sort.Strings(matches)
					for _, m := range matches {
						read(m, depth+1)
					}
				}
			}
		}
	}
	read(filepath.Join(home, ".ssh", "config"), 0)
	return hosts
}
