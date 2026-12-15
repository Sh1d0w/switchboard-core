package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"sync"

	"github.com/Sh1d0w/switchboard-core/internal/core/llm"
)

// Images in a model request, and a model's limit on them.
//
// An agent's conversation goes whole with every request, so each screenshot it ever read is
// in each later one. A model server that takes at most N images per request (a self-hosted
// one's --vision-max-images, vLLM's --limit-mm-per-prompt, a vendor's own cap) refuses every
// request once a chat has read N+1, with a 400 OpenCode doesn't retry: the turn ends in an
// error, and so does each turn after it, the user's own messages included. A frontend agent
// was wedged that way after reading its fifth screenshot.
//
// The gateway learns the limit from that refusal, resends the request once with only the
// newest N images (each older one replaced by a line saying it was left out), and caps the
// model's requests the same way from then on. Nothing changes for a model that never refuses.

// imageLimits: model id → the most images a request to it may hold, as its server said.
// Learned again after a restart, at the cost of one refused request.
var imageLimits sync.Map

func imageLimit(modelID string) int {
	if v, ok := imageLimits.Load(modelID); ok {
		return v.(int)
	}
	return 0
}

// imageLimitRE reads a limit from a refusal: "a request may hold at most 4 images
// (--vision-max-images); it has 5", vLLM's "At most 4 image(s) may be provided in one
// request", "a maximum of 100 images".
var imageLimitRE = lazyRegexp(`(?i)(?:at most|maximum of|max(?:imum)? is) (\d+) image`)

func parseImageLimit(msg []byte) int {
	m := imageLimitRE.FindSubmatch(msg)
	if m == nil {
		return 0
	}
	n, err := strconv.Atoi(string(m[1]))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// imageRoute: the requests whose images the gateway can count and leave out.
func imageRoute(kind, suffix string) bool {
	switch kind {
	case KindAnthropic:
		return suffix == "/messages"
	case KindCompatible, KindOpenRouter:
		return suffix == "/chat/completions"
	}
	return false
}

// isImagePart: a typed content part that is an image (chat completions' image_url,
// Anthropic's image, the Responses API's input_image).
func isImagePart(o map[string]any) bool {
	switch o["type"] {
	case "image_url", "image", "input_image":
		return true
	}
	return false
}

// toolInputKeys: keys under which a request repeats what a tool was called with (Anthropic's
// tool_use input, function arguments): the agent's own data, never an image the model sees.
var toolInputKeys = map[string]bool{"input": true, "arguments": true, "args": true, "function_call": true}

// walkImages calls f on each image part under v, in the order they appear; f's result
// replaces the part.
func walkImages(v any, f func(map[string]any) any) any {
	switch x := v.(type) {
	case map[string]any:
		if isImagePart(x) {
			return f(x)
		}
		for k, c := range x {
			if !toolInputKeys[k] {
				x[k] = walkImages(c, f)
			}
		}
	case []any:
		for i, c := range x {
			x[i] = walkImages(c, f)
		}
	}
	return v
}

// capImages returns body with at most limit images in its messages: the newest are kept,
// each older one becomes a text part saying it was left out. n is how many it left out (0:
// body is returned as it was). Only the messages field changes; the other top-level fields
// keep their bytes and order.
func capImages(kind, suffix string, body []byte, limit int) (out []byte, n int, err error) {
	if limit < 0 || !imageRoute(kind, suffix) || !bytes.Contains(body, []byte("image")) {
		return body, 0, nil
	}
	fields, err := llm.TopLevel(body)
	if err != nil {
		return nil, 0, err
	}
	i := fields.Find("messages")
	if i < 0 {
		return body, 0, nil
	}
	d := json.NewDecoder(bytes.NewReader(fields[i].Raw))
	d.UseNumber() // (numbers go back as they came)
	var msgs any
	if err := d.Decode(&msgs); err != nil {
		return nil, 0, err
	}
	total := 0
	walkImages(msgs, func(o map[string]any) any { total++; return o })
	drop := total - limit
	if drop <= 0 {
		return body, 0, nil
	}
	note := fmt.Sprintf("[Switchboard] An image was here. This model takes at most %d images per request, so only the newest %d are sent; look at it again if you still need it.", limit, limit)
	seen := 0
	msgs = walkImages(msgs, func(o map[string]any) any {
		seen++
		if seen > drop {
			return o
		}
		return map[string]any{"type": "text", "text": note}
	})
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(msgs); err != nil {
		return nil, 0, err
	}
	fields[i].Raw = bytes.TrimRight(buf.Bytes(), "\n")
	return fields.JSON(len(body)), drop, nil
}

// imageCapTransport sends a model request and, when its server refuses it for holding more
// images than it takes, learns that limit for the model and sends it once more with only the
// newest ones. Any other answer passes on as it came.
type imageCapTransport struct {
	base          http.RoundTripper
	kind, suffix  string
	modelID, chat string
	body          []byte // the request's body, as sent the first time
	resent        []byte // the body sent again with fewer images, when the vendor refused the first
}

func (c *imageCapTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := c.base.RoundTrip(r)
	if err != nil || resp.StatusCode < 400 || resp.StatusCode >= 500 {
		return resp, err
	}
	peek, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	limit := parseImageLimit(peek)
	var capped []byte
	n := 0
	if limit > 0 {
		capped, n, err = capImages(c.kind, c.suffix, c.body, limit)
	}
	if limit == 0 || err != nil || n == 0 { // not about images, or nothing to leave out: as it came
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(peek), resp.Body), resp.Body}
		return resp, nil
	}
	resp.Body.Close()
	if prev := imageLimit(c.modelID); prev != limit {
		imageLimits.Store(c.modelID, limit)
		log.Printf("gateway %s: model %s takes at most %d images per request; older ones are left out from now on", c.chat, c.modelID, limit)
	}
	c.resent = capped // (the body the response answers: the context breakdown reads it, net.go)
	// The request sent again stays reachable through the response (its Request) while it
	// streams: its reader lets go of the body at its end, and the copy kept for the
	// transport's rewind is released once the transport answers or fails (heldBody, net.go).
	held := &heldBody{b: capped}
	again := r.Clone(r.Context())
	again.Body, _ = held.open()
	again.ContentLength = int64(len(capped))
	again.GetBody = held.open
	return heldRelease{base: c.base, held: held}.RoundTrip(again)
}
