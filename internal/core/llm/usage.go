package llm

import "github.com/anthropics/anthropic-sdk-go/v2"

// Usage is one model response's tokens: input not served from cache, cache reads, cache
// writes, and output (reasoning included; reasoning alone, when the vendor says).
type Usage struct {
	Input, Cached, CacheWrite, Output, Reasoning int64
	// Cost in USD as the vendor charged it, for vendors that report it (OpenRouter's
	// usage.cost); 0 otherwise, and then the model's prices give the cost.
	Cost float64
}

// Read takes the usage a vendor reported in a response or one event of a stream (decoded
// JSON), where vendors put it: at the top ("usage", Google's "usageMetadata"), or in
// "message" (Anthropic's message_start) or "response" (OpenAI Responses events). Not deeper:
// a model's own output could contain a "usage" key. Each field keeps the largest value it
// reaches, since vendors repeat or grow it event by event.
func (u *Usage) Read(v any) {
	x, ok := v.(map[string]any)
	if !ok {
		return
	}
	for _, k := range []string{"usage", "usageMetadata"} {
		if o, ok := x[k].(map[string]any); ok {
			u.take(o)
		}
	}
	for _, k := range []string{"message", "response"} {
		if inner, ok := x[k].(map[string]any); ok {
			if o, ok := inner["usage"].(map[string]any); ok {
				u.take(o)
			}
		}
	}
}

func num(v any) int64 {
	f, _ := v.(float64)
	if f < 0 || f > 1e12 {
		return 0
	}
	return int64(f)
}

func (u *Usage) take(o map[string]any) {
	up := func(dst *int64, v int64) { *dst = max(*dst, v) }
	sub := func(k, f string) any { d, _ := o[k].(map[string]any); return d[f] }
	// Anthropic, OpenAI Responses
	up(&u.Input, num(o["input_tokens"]))
	up(&u.Output, num(o["output_tokens"]))
	up(&u.Cached, num(o["cache_read_input_tokens"]))
	up(&u.CacheWrite, num(o["cache_creation_input_tokens"]))
	up(&u.Cached, num(sub("input_tokens_details", "cached_tokens")))
	up(&u.Reasoning, num(sub("output_tokens_details", "reasoning_tokens")))
	// OpenAI Chat Completions and compatible servers
	up(&u.Input, num(o["prompt_tokens"]))
	up(&u.Output, num(o["completion_tokens"]))
	up(&u.Cached, num(sub("prompt_tokens_details", "cached_tokens")))
	up(&u.CacheWrite, num(sub("prompt_tokens_details", "cache_write_tokens"))) // OpenRouter
	up(&u.Reasoning, num(sub("completion_tokens_details", "reasoning_tokens")))
	if c, ok := o["cost"].(float64); ok && c > 0 && c < 1e6 { // OpenRouter: USD charged
		u.Cost = max(u.Cost, c)
	}
	// Google
	up(&u.Input, num(o["promptTokenCount"]))
	up(&u.Output, num(o["candidatesTokenCount"])+num(o["thoughtsTokenCount"]))
	up(&u.Cached, num(o["cachedContentTokenCount"]))
	up(&u.Reasoning, num(o["thoughtsTokenCount"]))
}

// AnthropicUsage is the usage of an Anthropic message, as the SDK reads it.
func AnthropicUsage(u anthropic.Usage) Usage {
	return Usage{Input: u.InputTokens, Output: u.OutputTokens, Cached: u.CacheReadInputTokens, CacheWrite: u.CacheCreationInputTokens}
}

// Normalise makes a vendor's count of input exclude cache reads and writes, as Anthropic
// counts: every other kind (OpenAI, Google, OpenRouter, OpenAI-compatible servers) counts
// them in its input. A cost is kept only from a vendor known to report what it charged
// (OpenRouter).
func (u Usage) Normalise(kind string) Usage {
	if kind != KindAnthropic {
		u.Input = max(0, u.Input-u.Cached-u.CacheWrite)
	}
	if kind != KindOpenRouter {
		u.Cost = 0
	}
	return u
}
