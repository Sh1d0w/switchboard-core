package llm

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestShape(t *testing.T) {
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
		got, err := Shape(c.kind, c.suffix, []byte(c.body), c.step, c.effort, c.tier)
		if err != nil || string(got) != c.want {
			t.Errorf("%s:\n got %s (%v)\nwant %s", c.name, got, err, c.want)
		}
	}
	if _, err := Shape(KindAnthropic, "/messages", []byte(`[1]`), true, "high", ""); err == nil {
		t.Error("a body that isn't an object was shaped")
	}
}

func TestShapeChatGPTPlan(t *testing.T) {
	for _, c := range []struct{ name, in, want string }{
		{"a step", `{"model":"m","stream":true,"store":true,"max_output_tokens":9,"temperature":1,"metadata":{},"input":[{"role":"system","content":"s"},{"type":"reasoning","encrypted_content":"x"},{"role":"user","content":"u"}],"tools":[{"type":"function","name":"bash"},{"type":"web_search"},{"type":"custom","name":"patch"}],"reasoning":{"effort":"low","summary":"auto"}}`,
			`{"model":"m","stream":true,"store":false,"input":[{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"bash"},{"type":"custom","name":"patch"}]},{"role":"developer","content":"s"},{"type":"reasoning","encrypted_content":"x"},{"role":"user","content":"u"}],"tools":[{"type":"web_search"}],"reasoning":{"summary":"auto","effort":"high"}}`},
		{"text as input", `{"model":"m","stream":true,"input":"hello"}`,
			`{"model":"m","stream":true,"input":[{"content":"hello","role":"user"}],"reasoning":{"effort":"high"},"store":false}`},
	} {
		got, err := ShapeChatGPTPlan([]byte(c.in), true, "high")
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var g, w any
		if json.Unmarshal(got, &g) != nil || json.Unmarshal([]byte(c.want), &w) != nil || !reflect.DeepEqual(g, w) {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
	}
	for _, in := range []string{`{"model":"m","input":[]}`, `{"model":"m","stream":false,"input":[]}`, `{"stream":true,"previous_response_id":"r","input":[]}`, `{"stream":true,"input":7}`, `{"stream":true}`, `[]`} {
		if _, err := ShapeChatGPTPlan([]byte(in), true, ""); err == nil {
			t.Errorf("%s was taken", in)
		}
	}
}
