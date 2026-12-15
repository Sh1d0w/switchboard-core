package llm

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// SafeCallID is a tool call's id as every vendor takes it: letters, digits, "_" and "-" only, at
// most 64 characters (Anthropic refuses any other in a conversation). A conversation can change
// model between turns, so a call another vendor named ("call:0", "functions.read.1", Gemini's
// none) goes to the next one in this form. The same id always comes out the same, and an id that
// had to change gets a hash of the original, so two calls never end up sharing one.
func SafeCallID(id string) string {
	if id != "" && len(id) <= maxCallID && strings.Trim(id, callIDChars) == "" {
		return id
	}
	clean := strings.Map(func(r rune) rune {
		if r < 0x80 && strings.ContainsRune(callIDChars, r) {
			return r
		}
		return '_'
	}, id)
	sum := sha256.Sum256([]byte(id))
	tag := "_" + hex.EncodeToString(sum[:6])
	return clean[:min(len(clean), maxCallID-len(tag))] + tag
}

const (
	maxCallID   = 64
	callIDChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-"
)
