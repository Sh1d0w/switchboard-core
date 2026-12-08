package backup

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Backups are named switchboard-<UTC time>-s<schema>-<version>.sbbk, so a listing shows
// when each was made and by which version without downloading anything, sorts by time, and
// retention never touches other objects in the bucket.

var nameRe = regexp.MustCompile(`^switchboard-(\d{8}T\d{6}Z)-s(\d{1,6})-([A-Za-z0-9._+-]{1,80})\.sbbk$`)

// ObjectName is a new backup's name (without the prefix).
func ObjectName(created time.Time, schema int, build string) string {
	b := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._+-", r) {
			return r
		}
		return '_'
	}, build)
	if b == "" {
		b = "dev"
	}
	if len(b) > 80 {
		b = b[:80]
	}
	return fmt.Sprintf("switchboard-%s-s%d-%s.sbbk", created.UTC().Format("20060102T150405Z"), schema, b)
}

// Listed is a backup found in storage.
type Listed struct {
	Name    string    `json:"name"` // without the prefix
	Created time.Time `json:"created"`
	Schema  int       `json:"schema"`
	Build   string    `json:"build"`
	Size    int64     `json:"size"`
}

// ParseName reads a backup's name; ok is false for anything else.
func ParseName(name string) (Listed, bool) {
	m := nameRe.FindStringSubmatch(name)
	if m == nil {
		return Listed{}, false
	}
	t, err := time.Parse("20060102T150405Z", m[1])
	if err != nil {
		return Listed{}, false
	}
	s, _ := strconv.Atoi(m[2])
	return Listed{Name: name, Created: t, Schema: s, Build: m[3]}, true
}

// Backups lists the backups under the client's prefix, newest first.
func Backups(objs []Object, prefix string) []Listed {
	var out []Listed
	for _, o := range objs {
		rest, ok := strings.CutPrefix(o.Key, prefix)
		if !ok || strings.Contains(rest, "/") {
			continue
		}
		if l, ok := ParseName(rest); ok {
			l.Size = o.Size
			out = append(out, l)
		}
	}
	slices.SortFunc(out, func(a, b Listed) int { return b.Created.Compare(a.Created) })
	return out
}

// Expired is what retention removes to keep the newest keep backups.
func Expired(backups []Listed, keep int) []Listed {
	if keep < 1 {
		keep = 1
	}
	if len(backups) <= keep {
		return nil
	}
	return backups[keep:]
}
