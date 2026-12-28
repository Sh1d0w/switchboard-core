package llm

import (
	"encoding/json"
	"strings"
	"testing"
)

// Each vendor is sent an image its own way, after the message's text; one without its bytes
// isn't sent, and none is stored with the message.
func TestImagesPerVendor(t *testing.T) {
	m := Message{Role: RoleUser, Text: "look", Images: []Image{{ID: "a", Mime: "image/png", Data: []byte("img")}, {ID: "gone", Mime: "image/png"}}}
	google, err := googleContents([]Message{m})
	if err != nil {
		t.Fatal(err)
	}
	for name, x := range map[string]struct {
		body any
		want string
	}{
		"anthropic": {anthropicMessages([]Message{m}), `"source":{"data":"aW1n","media_type":"image/png","type":"base64"}`},
		"chat":      {chatMessages(Request{Messages: []Message{m}}), `{"image_url":{"url":"data:image/png;base64,aW1n"},"type":"image_url"}`},
		"responses": {responsesInput([]Message{m}), `{"image_url":"data:image/png;base64,aW1n","type":"input_image"}`},
		"google":    {google, `{"inlineData":{"data":"aW1n","mimeType":"image/png"}}`},
	} {
		b, _ := json.Marshal(x.body)
		if !strings.Contains(string(b), x.want) || strings.Index(string(b), "look") > strings.Index(string(b), "aW1n") || strings.Count(string(b), "aW1n") != 1 {
			t.Errorf("%s: %s", name, b)
		}
	}
	if b, _ := json.Marshal(m); strings.Contains(string(b), "aW1n") {
		t.Errorf("stored with its bytes: %s", b)
	}
}
