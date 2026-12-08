package core

import "testing"

func TestShapeBody(t *testing.T) {
	for _, c := range []struct {
		name, kind, suffix, body string
		step                     bool
		effort, tier, want       string
	}{
		{"anthropic: effort merged, other output_config keys and the order kept", KindAnthropic, "/messages",
			`{"model":"claude-opus-5-5","output_config":{"task_budget":{"type":"tokens","total":20000},"effort":"high"},"max_tokens":32000,"messages":[{"role":"user","content":"x"}]}`,
			true, "low", "",
			`{"model":"claude-opus-5-5","output_config":{"effort":"low","task_budget":{"type":"tokens","total":20000}},"max_tokens":32000,"messages":[{"role":"user","content":"x"}]}`},
		{"anthropic: output_config made", KindAnthropic, "/messages",
			`{"model":"m","thinking":{"type":"adaptive"},"max_tokens":1.0e4}`, true, "max", "",
			`{"model":"m","thinking":{"type":"adaptive"},"max_tokens":1.0e4,"output_config":{"effort":"max"}}`},
		{"anthropic: another spelling replaced, never sent twice", KindAnthropic, "/messages",
			`{"model":"m","Output_Config":{"format":{"type":"json"}}}`, true, "high", "",
			`{"model":"m","output_config":{"effort":"high","format":{"type":"json"}}}`},
		{"anthropic: no effort chosen, the agent's own taken out", KindAnthropic, "/messages",
			`{"model":"m","output_config":{"effort":"max","format":{"type":"json"}},"stream":true}`, true, "", "",
			`{"model":"m","output_config":{"format":{"type":"json"}},"stream":true}`},
		{"anthropic: no effort chosen, an output_config left empty goes", KindAnthropic, "/messages",
			`{"model":"m","output_config":{"effort":"max"}}`, true, "", "", `{"model":"m"}`},
		{"anthropic: the same effort already, the same bytes", KindAnthropic, "/messages",
			`{"model":"m", "output_config":{"effort":"high"}}`, true, "high", "", `{"model":"m", "output_config":{"effort":"high"}}`},
		{"anthropic: not a step (a title), untouched", KindAnthropic, "/messages",
			`{"model":"m","output_config":{"effort":"low"}}`, false, "max", "", `{"model":"m","output_config":{"effort":"low"}}`},
		{"anthropic: count_tokens untouched", KindAnthropic, "/messages/count_tokens",
			`{"model":"m"}`, true, "high", "", `{"model":"m"}`},
		{"anthropic: no tier on Anthropic", KindAnthropic, "/messages",
			` {"model":"m"} `, false, "", "flex", ` {"model":"m"} `},
		{"openrouter: effort over max_tokens and reasoning_effort, tier added", KindOpenRouter, "/chat/completions",
			`{"model":"a/b","reasoning":{"max_tokens":8000,"exclude":false},"reasoning_effort":"low","messages":[],"stream":true}`, true, "medium", "flex",
			`{"model":"a/b","reasoning":{"effort":"medium","exclude":false},"messages":[],"stream":true,"service_tier":"flex"}`},
		{"openrouter: effort turns reasoning on", KindOpenRouter, "/chat/completions",
			`{"model":"a/b","reasoning":{"enabled":false}}`, true, "low", "",
			`{"model":"a/b","reasoning":{"effort":"low"}}`},
		{"openrouter: no effort chosen, the agent's own taken out", KindOpenRouter, "/chat/completions",
			`{"model":"a/b","reasoning":{"effort":"high","exclude":true},"reasoning_effort":"high"}`, true, "", "",
			`{"model":"a/b","reasoning":{"exclude":true}}`},
		{"openrouter: not a step: reasoning left alone, tier still added", KindOpenRouter, "/chat/completions",
			`{"model":"a/b","reasoning":{"enabled":false,"max_tokens":100}}`, false, "high", "priority",
			`{"model":"a/b","reasoning":{"enabled":false,"max_tokens":100},"service_tier":"priority"}`},
		{"openrouter: not a step, no tier: the same bytes", KindOpenRouter, "/chat/completions",
			`{"model":"a/b","reasoning":{"effort":"high"}}`, false, "low", "", `{"model":"a/b","reasoning":{"effort":"high"}}`},
		{"openrouter: nothing to change, the same bytes", KindOpenRouter, "/chat/completions",
			"{\"model\" : \"a/b\",\n \"n\":1.50}", true, "", "", "{\"model\" : \"a/b\",\n \"n\":1.50}"},
		{"self-hosted: reasoning_effort added", KindCompatible, "/chat/completions",
			`{"model":"m","messages":[],"tools":[{}],"stream":true}`, true, "high", "",
			`{"model":"m","messages":[],"tools":[{}],"stream":true,"reasoning_effort":"high"}`},
		{"self-hosted: the agent's own replaced in place, another spelling too", KindCompatible, "/chat/completions",
			`{"model":"m","Reasoning_Effort":2,"stream":true}`, true, "low", "",
			`{"model":"m","reasoning_effort":"low","stream":true}`},
		{"self-hosted: the same effort already, the same bytes", KindCompatible, "/chat/completions",
			`{"model":"m", "reasoning_effort":"medium"}`, true, "medium", "", `{"model":"m", "reasoning_effort":"medium"}`},
		{"self-hosted: no effort chosen, the agent's own taken out", KindCompatible, "/chat/completions",
			`{"model":"m","reasoning_effort":"max","stream":true}`, true, "", "", `{"model":"m","stream":true}`},
		{"self-hosted: no effort chosen, nothing sent: the same bytes", KindCompatible, "/chat/completions",
			"{\"model\" : \"m\"}", true, "", "", "{\"model\" : \"m\"}"},
		{"self-hosted: not a step (a title), untouched", KindCompatible, "/chat/completions",
			`{"model":"m","reasoning_effort":"low"}`, false, "high", "", `{"model":"m","reasoning_effort":"low"}`},
		{"self-hosted: other routes untouched", KindCompatible, "/responses",
			`{"model":"m"}`, true, "high", "", `{"model":"m"}`},
		{"self-hosted: no tier", KindCompatible, "/chat/completions",
			`{"model":"m"}`, false, "", "flex", `{"model":"m"}`},
		{"openai: untouched", KindOpenAI, "/chat/completions", `{"model":"gpt"}`, true, "high", "flex", `{"model":"gpt"}`},
	} {
		got, err := shapeBody(c.kind, c.suffix, []byte(c.body), c.step, c.effort, c.tier)
		if err != nil || string(got) != c.want {
			t.Errorf("%s:\n got %s (%v)\nwant %s", c.name, got, err, c.want)
		}
	}
	if _, err := shapeBody(KindAnthropic, "/messages", []byte(`[1]`), true, "high", ""); err == nil {
		t.Error("a body that isn't an object was shaped")
	}
}

// What a 403 sent with a tier says: the tier when OpenRouter's error names it, else only as
// a possible cause, with OpenRouter's own message.
func TestTierRefusalNotice(t *testing.T) {
	if got := tierRefusalNotice("OR", "priority", []byte(`{"error":{"message":"Service tier 'priority' is not enabled for this workspace"}}`)); got !=
		`OR refused the "priority" service tier (HTTP 403): the account's workspace doesn't allow it. Set the service tier back to OpenRouter's default in Settings → Models (OR), or switch this chat to another model.` {
		t.Errorf("tier: %s", got)
	}
	if got := tierRefusalNotice("OR", "flex", []byte(`{"error":{"message":"This model is not available in your region"}}`)); got !=
		`OR refused a request (HTTP 403): This model is not available in your region. The provider's "flex" service tier may be the cause, if its workspace doesn't allow it (Settings → Models, OR).` {
		t.Errorf("other: %s", got)
	}
}
