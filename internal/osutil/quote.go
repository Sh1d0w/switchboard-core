package osutil

import (
	"strings"
	"unicode"
)

// ShellQuote quotes s for a POSIX shell: as it is when it is only letters, digits and
// @%_+=:,./-~ (and doesn't start with ~, which would be expanded), so a command reads naturally;
// otherwise in single quotes (a single quote inside ends them, adds an escaped one and
// starts them again).
func ShellQuote(s string) string {
	safe := s != "" && s[0] != '~'
	for _, r := range s {
		if !(unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("@%_+=:,./-~", r)) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
