package store

import "strings"

// MaxRole is how long a helper's role may be.
const MaxRole = 40

// CleanRole is a helper's role as it's kept and shown: an agent names it, and it lands in the
// helper's instructions and in other agents' messages and lists, so it is one short line of
// plain characters (letters, digits, space, _ . -; anything else becomes "-"), at most
// MaxRole long. Roles are cleaned when a helper starts and whenever a row is read (rows from
// before were stored as the agent wrote them).
func CleanRole(role string) string {
	b := []byte(strings.TrimSpace(role))
	out := make([]byte, 0, min(len(b), MaxRole))
	for _, r := range string(b) {
		if len(out) == MaxRole {
			break
		}
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == ' ', r == '_', r == '.', r == '-':
			out = append(out, byte(r))
		default:
			out = append(out, '-')
		}
	}
	return strings.TrimSpace(string(out))
}
