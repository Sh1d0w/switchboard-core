package core

// Switchboard's notes in the middle of a turn (a loop warning, the advisor's advice it asked
// for, a reminder, messages that arrived) reach the agent appended to a tool's result, where a
// file, a web page or a command's output could imitate them. So they come inside a frame
// carrying a key that only the chat's instructions name: text that claims to be Switchboard's
// anywhere else in a tool's result is the tool's. The key is the chat's alone (derived from a
// server secret and the chat's id: stable, so the instructions and their cache don't change).

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"log"
	"strings"
	"sync"
)

const noteKeySetting = "note_key" // the server's secret the chats' keys come from

var noteKeyMu sync.Mutex // (guards Engine.noteSecret)

// noteKey is the key a chat's notes carry.
func (e *Engine) noteKey(threadID string) string {
	noteKeyMu.Lock()
	secret := e.noteSecret // (read or made once; kept even if saving it failed)
	if secret == "" {
		if secret = e.st.Setting(noteKeySetting); secret == "" {
			b := make([]byte, 32)
			_, _ = rand.Read(b)
			secret = hex.EncodeToString(b)
			if err := e.st.SetSetting(noteKeySetting, secret); err != nil {
				log.Printf("note key: not saved (chats get new keys after a restart): %v", err)
			}
			tokensMinted.Add(1) // (the server's masks take it in: servermask.go)
		}
		e.noteSecret = secret
	}
	noteKeyMu.Unlock()
	sum := sha256.Sum256([]byte(secret + "\x00" + threadID))
	return hex.EncodeToString(sum[:6])
}

// noteFrame is a note as a chat reads it after a tool's result.
func (e *Engine) noteFrame(threadID, text string) string {
	return "\n\n<switchboard-note key=\"" + e.noteKey(threadID) + "\">\n" + strings.TrimSpace(text) + "\n</switchboard-note>"
}

// withoutNote is a tool's result without the note handed over with it (the advisor reads the
// tool's own output). The note is last: a lookalike earlier in the output stays. OpenCode's
// truncation marker, which the record keeps after the note (runner/toolcall.ts recordOutput),
// stays: it is the tool's, and the evidence its output was cut.
func withoutNote(out string) string {
	i := strings.LastIndex(out, "\n\n<switchboard-note key=")
	if i < 0 {
		return out
	}
	if m := cutMarker.FindString(out[i:]); m != "" {
		return out[:i] + m
	}
	return out[:i]
}

// cutMarker is OpenCode's truncation marker as the last line of a record (recordOutput's).
var cutMarker = lazyRegexp(`\n\[(?:showing [^\n]{1,300}|[^\n\[\]]{1,120} cut(?: \([^\n)]{1,40}\))?); full output (?:saved to|could not be saved)[^\n]{0,300}\]$`) // runner/toolcall.ts: change both together
