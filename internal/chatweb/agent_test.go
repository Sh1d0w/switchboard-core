package chatweb

import (
	"encoding/json"
	"strings"
	"testing"
)

// The log reads a command as Chrome does and says what it couldn't read: a member's name in
// another case changes nothing, a name written with escapes is read, a command inside
// Target.sendMessageToTarget is the page's, and a binary message, one too large and one that
// isn't JSON are counted in a line.
func TestAgentCommandsCantHide(t *testing.T) {
	v, now := testView()
	v.event(cdpEvent{Method: "Target.targetCreated", Params: json.RawMessage(`{"targetInfo":{"targetId":"ABC123","type":"page","url":"about:blank"}}`)})
	c := v.newAgentConn()
	fa, fc := c.taps(func() {})
	feedAll(t, fa, []byte(upgradeReq), 0)
	feedAll(t, fc, []byte(upgradeResp), 0)
	send := func(op byte, s string) { feedAll(t, fa, frame(op, true, true, []byte(s), 0), 0) }
	send(opText, `{"id":1,"method":"Input.dispatchMouseEvent","Method":"Page.reload","METHOD":"x","params":{"type":"mousePressed","Type":"mouseMoved","x":3,"y":4,"X":-1}}`)
	send(opText, `{"id":2,"method":"Input.dispatchKeyEvent","params":{"type":"keyDown","key":"Enter"}}`)
	send(opText, `{"id":3,"method":"Target.sendMessageToTarget","params":{"targetId":"ABC123","message":"{\"id\":1,\"method\":\"Input.dispatchMouseEvent\",\"params\":{\"type\":\"mousePressed\",\"x\":5,\"y\":6,\"button\":\"right\"}}"}}`)
	send(opBin, "\xd8\x5a\x00\x00\x00\x01\xa0")
	send(opText, `{/* "Input.insertText" */}`)
	send(opText, `{"id":4,"method":"Runtime.evaluate","params":{"expression":"`+strings.Repeat("x", agentMsgMax)+`"}}`)
	send(opText, `{"id":5,"method":"Runtime.evaluate","params":{"expression":"1"}}`)
	c.close()
	<-c.done
	want := "click: clicked\nkey: pressed Enter\nclick: right-clicked\nmore: 3 commands the log couldn't read\nscript: ran a script\n"
	if got := texts(logged(t, v, now)); got != "tab: opened a tab\n"+want {
		t.Errorf("lines:\n%s\nwant\n%s", got, want)
	}
	if got := logged(t, v, now)[1]; got.X == nil || *got.X != 3 || *got.Y != 4 {
		t.Errorf("the click's point: %+v", got)
	}
	// a connection whose frames can't be followed says so once, and its bytes are use
	used := 0
	c = v.newAgentConn()
	fa, fc = c.taps(func() { used++ })
	feedAll(t, fa, []byte(upgradeReq), 0)
	feedAll(t, fc, []byte(upgradeResp), 0)
	feedAll(t, fa, frame(opText, true, true, []byte(`{}`), 0x40), 0) // (compressed)
	feedAll(t, fa, frame(opText, true, true, []byte(`{}`), 0x40), 0)
	c.close()
	<-c.done
	if got := texts(logged(t, v, now)); !strings.HasSuffix(got, "script: ran a script\nmore: a command the log couldn't read\n") || used < 3 {
		t.Errorf("used %d, lines:\n%s", used, got)
	}
}
