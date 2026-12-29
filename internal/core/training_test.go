package core

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// words returns n distinct-looking words starting with tag, so texts are long
// enough for the default token bounds and distinct from each other.
func words(tag string, n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(tag)
		b.WriteString(string(rune('a' + i%26)))
		b.WriteString(string(rune('0' + i%10)))
	}
	return b.String()
}

// ev builds one event; pairs are written explicitly in each test for clarity.
func ev(typ string, payload map[string]any) store.Event {
	b, _ := json.Marshal(payload)
	return store.Event{Type: typ, Payload: b}
}

func run(evs []store.Event, entry ExportEntry, opts TrainingOptions) ([]trainingExample, map[string]int) {
	st := newStats(opts)
	cands, dropped := trainingCandidates(evs, entry, opts, st)
	return filterExamples(cands, opts, dropped), dropped
}

func TestTrainingChunkJoiningAndExclusions(t *testing.T) {
	entry := ExportEntry{ID: "c1", Project: "P", ModelID: "m1"}
	evs := []store.Event{
		ev("user_message", map[string]any{"text": words("prompt", 30)}),
		ev("run_started", map[string]any{}),
		ev("reasoning", map[string]any{"text": "SECRET-THOUGHT " + words("thought", 30)}),
		ev("assistant_text", map[string]any{"text": words("reply", 15)}),
		ev("assistant_text", map[string]any{"text": words("reply", 15)}),
		ev("run_finished", map[string]any{"stop_reason": "end_turn"}),
	}
	kept, dropped := run(evs, entry, DefaultTrainingOptions())
	if len(kept) != 1 {
		t.Fatalf("kept %d, dropped %v", len(kept), dropped)
	}
	got := kept[0].Messages[1].Content
	if !strings.Contains(got, "\n\n") || strings.Count(got, "reply") < 2 {
		t.Errorf("chunks not joined: %q", got[:80])
	}
	if strings.Contains(got, "SECRET-THOUGHT") {
		t.Errorf("reasoning leaked into the response")
	}
	if kept[0].Source.Model != "m1" || kept[0].Source.SourceKind != "user_chat" {
		t.Errorf("source: %+v", kept[0].Source)
	}
	// a turn with tool calls is narration around calls, not a single-turn answer
	evs = []store.Event{
		ev("user_message", map[string]any{"text": words("prompt", 30)}),
		ev("run_started", map[string]any{}),
		ev("assistant_text", map[string]any{"text": words("reply", 15)}),
		ev("tool_call", map[string]any{"title": "read", "status": "completed", "output": "TOOL-OUTPUT"}),
		ev("assistant_text", map[string]any{"text": words("reply", 15)}),
		ev("run_finished", map[string]any{"stop_reason": "end_turn"}),
	}
	if kept, dropped := run(evs, entry, DefaultTrainingOptions()); len(kept) != 0 || dropped["tool_turn"] != 1 {
		t.Fatalf("tool turn kept %d dropped %v", len(kept), dropped)
	}
}

func TestTrainingIncompleteTurnsDropped(t *testing.T) {
	entry := ExportEntry{ID: "c1", Project: "P", ModelID: "m1"}
	opts := DefaultTrainingOptions()
	cases := []struct {
		name string
		evs  []store.Event
		want string
	}{
		{"error then error stop", []store.Event{
			ev("user_message", map[string]any{"text": words("p", 30)}),
			ev("run_started", map[string]any{}),
			ev("error", map[string]any{"message": "boom"}),
			ev("assistant_text", map[string]any{"text": words("r", 30)}),
			ev("run_finished", map[string]any{"stop_reason": "error"}),
		}, "bad_stop_reason"},
		{"cancelled", []store.Event{
			ev("user_message", map[string]any{"text": words("p", 30)}),
			ev("run_started", map[string]any{}),
			ev("assistant_text", map[string]any{"text": words("r", 30)}),
			ev("run_finished", map[string]any{"stop_reason": "cancelled"}),
		}, "bad_stop_reason"},
		{"max_tokens", []store.Event{
			ev("user_message", map[string]any{"text": words("p", 30)}),
			ev("run_started", map[string]any{}),
			ev("assistant_text", map[string]any{"text": words("r", 30)}),
			ev("run_finished", map[string]any{"stop_reason": "max_tokens"}),
		}, "bad_stop_reason"},
		{"no finish", []store.Event{
			ev("user_message", map[string]any{"text": words("p", 30)}),
			ev("run_started", map[string]any{}),
			ev("assistant_text", map[string]any{"text": words("r", 30)}),
		}, "missing_run_finished"},
		{"no response", []store.Event{
			ev("user_message", map[string]any{"text": words("p", 30)}),
			ev("run_started", map[string]any{}),
			ev("run_finished", map[string]any{"stop_reason": "end_turn"}),
		}, "no_response"},
	}
	for _, c := range cases {
		kept, dropped := run(c.evs, entry, opts)
		if dropped[c.want] != 1 {
			t.Errorf("%s: dropped %v, want %s:1", c.name, dropped, c.want)
		}
		if len(kept) != 0 {
			t.Errorf("%s: kept %d, want 0", c.name, len(kept))
		}
	}
	// several prompts batched into one run join into one prompt
	evs := []store.Event{
		ev("user_message", map[string]any{"text": words("one", 30)}),
		ev("user_message", map[string]any{"text": words("two", 30)}),
		ev("run_started", map[string]any{}),
		ev("assistant_text", map[string]any{"text": words("r", 30)}),
		ev("run_finished", map[string]any{"stop_reason": "end_turn"}),
	}
	kept, _ := run(evs, entry, opts)
	if len(kept) != 1 || !strings.Contains(kept[0].Messages[0].Content, "\n\n---\n\n") {
		t.Fatalf("batched prompts not joined: %+v", kept)
	}
	// a message sent during a prompt-less run must not steal its output
	evs = []store.Event{
		ev("run_started", map[string]any{"mail_ids": []int64{99}}),
		ev("user_message", map[string]any{"text": words("stray", 30), "queued": true}),
		ev("assistant_text", map[string]any{"text": words("other", 30)}),
		ev("run_finished", map[string]any{"stop_reason": "end_turn"}),
	}
	if kept, dropped := run(evs, entry, opts); len(kept) != 0 || dropped["queued_dropped"] != 1 {
		t.Fatalf("prompt-less run hijacked: kept %d dropped %v", len(kept), dropped)
	}
}

func TestTrainingRecoverableErrorAndQueuedMessage(t *testing.T) {
	entry := ExportEntry{ID: "c1", Project: "P", ModelID: "m1"}
	opts := DefaultTrainingOptions()
	// an error event for a recoverable tool outcome does not taint a turn
	// that still finishes end_turn (stop_reason is the clean-completion test)
	evs := []store.Event{
		ev("user_message", map[string]any{"text": words("p", 30)}),
		ev("run_started", map[string]any{}),
		ev("error", map[string]any{"message": "tool timed out, retrying"}),
		ev("assistant_text", map[string]any{"text": words("r", 30)}),
		ev("run_finished", map[string]any{"stop_reason": "end_turn"}),
	}
	if kept, _ := run(evs, entry, opts); len(kept) != 1 {
		t.Fatalf("recoverable error dropped a complete turn: %+v", kept)
	}
	// a message queued while the turn runs is dropped (interjection and
	// next-turn prompts are indistinguishable in stored events); the running
	// turn keeps its own prompt
	evs = []store.Event{
		ev("user_message", map[string]any{"text": words("first", 30)}),
		ev("run_started", map[string]any{}),
		ev("user_message", map[string]any{"text": words("queued", 30), "queued": true}),
		ev("assistant_text", map[string]any{"text": words("replyone", 30)}),
		ev("run_finished", map[string]any{"stop_reason": "end_turn"}),
		ev("run_started", map[string]any{}),
		ev("assistant_text", map[string]any{"text": words("replytwo", 30)}),
		ev("run_finished", map[string]any{"stop_reason": "end_turn"}),
	}
	kept, dropped := run(evs, entry, opts)
	if len(kept) != 1 || !strings.HasPrefix(kept[0].Messages[0].Content, "first") ||
		!strings.HasPrefix(kept[0].Messages[1].Content, "replyone") || dropped["queued_dropped"] != 1 {
		t.Fatalf("queued message mishandled: kept %+v dropped %v", kept, dropped)
	}
	// a message sent during /compact never pairs with the compaction summary
	evs = []store.Event{
		ev("run_started", map[string]any{"compact": true}),
		ev("user_message", map[string]any{"text": words("during", 30)}),
		ev("assistant_text", map[string]any{"text": words("summary", 30)}),
		ev("run_finished", map[string]any{"stop_reason": "end_turn", "compact": true}),
	}
	if kept, dropped := run(evs, entry, opts); len(kept) != 0 || dropped["queued_dropped"] != 1 {
		t.Fatalf("compact turn paired: kept %d dropped %v", len(kept), dropped)
	}
}

func TestTrainingQueuedFilterAndAttachments(t *testing.T) {
	entry := ExportEntry{ID: "c1", Project: "P", ModelID: "m1"}
	opts := DefaultTrainingOptions()
	// M2 was still queued when the run started (run_started.queued): it is
	// not part of this run's prompt, and its own turn never comes
	evs := []store.Event{
		{ID: 1, Type: "user_message", Payload: trainingJSON(t, map[string]any{"text": words("one", 30)})},
		{ID: 2, Type: "user_message", Payload: trainingJSON(t, map[string]any{"text": words("two", 30)})},
		ev("run_started", map[string]any{"queued": []int64{2}}),
		ev("assistant_text", map[string]any{"text": words("r", 30)}),
		ev("run_finished", map[string]any{"stop_reason": "end_turn"}),
	}
	kept, dropped := run(evs, entry, opts)
	if len(kept) != 1 || !strings.HasPrefix(kept[0].Messages[0].Content, "one") || dropped["queued_dropped"] != 1 {
		t.Fatalf("queued filter: kept %+v dropped %v", kept, dropped)
	}
	// a turn with attachments is not a text-only example
	evs = []store.Event{
		ev("user_message", map[string]any{"text": words("look", 30), "attachments": []any{map[string]any{"name": "shot.png"}}}),
		ev("run_started", map[string]any{}),
		ev("assistant_text", map[string]any{"text": words("r", 30)}),
		ev("run_finished", map[string]any{"stop_reason": "end_turn"}),
	}
	if kept, dropped := run(evs, entry, opts); len(kept) != 0 || dropped["attachment_turn"] != 1 {
		t.Fatalf("attachment turn: kept %d dropped %v", len(kept), dropped)
	}
}

func TestTrainingToolCallTextModelAndSeparatorJoin(t *testing.T) {
	entry := ExportEntry{ID: "c1", Project: "P", ModelID: "pv_0123456789/model-a"}
	opts := DefaultTrainingOptions()
	// a tool call written as text ends end_turn with no tool_call event (textcall.go)
	evs := []store.Event{
		ev("user_message", map[string]any{"text": words("prompt", 30)}),
		ev("run_started", map[string]any{}),
		ev("assistant_text", map[string]any{"text": `{"name":"bash","args":{"command":"go test ./internal/core/... -run TestExport -count=1 && git status --short"}}`}),
		ev("run_finished", map[string]any{"stop_reason": "end_turn"}),
	}
	if kept, dropped := run(evs, entry, opts); len(kept) != 0 || dropped["tool_call_text"] != 1 {
		t.Fatalf("tool-call text kept: kept %d dropped %v", len(kept), dropped)
	}
	fenced := "```json\n" + `{"name":"bash","arguments":{"command":"ls"}}` + "\n```"
	evs[2] = ev("assistant_text", map[string]any{"text": fenced})
	if kept, dropped := run(evs, entry, opts); len(kept) != 0 || dropped["tool_call_text"] != 1 {
		t.Fatalf("fenced tool-call text kept: kept %d dropped %v", len(kept), dropped)
	}
	inline := "```json " + `{"name":"bash","args":{"command":"ls"}}` + " ```"
	evs[2] = ev("assistant_text", map[string]any{"text": inline})
	if kept, dropped := run(evs, entry, opts); len(kept) != 0 || dropped["tool_call_text"] != 1 {
		t.Fatalf("inline fenced tool-call text kept: kept %d dropped %v", len(kept), dropped)
	}
	array := `[{"name":"bash","args":{"command":"ls"}}]`
	evs[2] = ev("assistant_text", map[string]any{"text": array})
	if kept, dropped := run(evs, entry, opts); len(kept) != 0 || dropped["tool_call_text"] != 1 {
		t.Fatalf("array tool-call text kept: kept %d dropped %v", len(kept), dropped)
	}

	// source.model carries the model name without the internal pv_ provider id,
	// and include/exclude match either form
	turn := func(prompt, reply string) []store.Event {
		return []store.Event{
			ev("user_message", map[string]any{"text": prompt}),
			ev("run_started", map[string]any{}),
			ev("assistant_text", map[string]any{"text": reply}),
			ev("run_finished", map[string]any{"stop_reason": "end_turn"}),
		}
	}
	kept, _ := run(turn(words("m", 30), words("r", 30)), entry, opts)
	if len(kept) != 1 || kept[0].Source.Model != "model-a" {
		t.Fatalf("model provenance has provider id: %+v", kept)
	}
	for _, inc := range [][]string{{"model-a"}, {"pv_0123456789/model-a"}} {
		o := opts
		o.IncludeModels = inc
		if got, _ := run(turn(words("m", 30), words("r", 30)), entry, o); len(got) != 1 {
			t.Errorf("include_models %v filtered out the model", inc)
		}
	}

	// a separator inside the user's own text must not confuse the run_started.queued unjoin
	part1 := words("one", 20) + "\n\n---\n\n" + words("inner", 20)
	part2 := words("two", 30)
	sepEvs := func(queued []int64) []store.Event {
		return []store.Event{
			{ID: 1, Type: "user_message", Payload: trainingJSON(t, map[string]any{"text": part1})},
			{ID: 2, Type: "user_message", Payload: trainingJSON(t, map[string]any{"text": part2})},
			ev("run_started", map[string]any{"queued": queued}),
			ev("assistant_text", map[string]any{"text": words("r", 30)}),
			ev("run_finished", map[string]any{"stop_reason": "end_turn"}),
		}
	}
	kept, _ = run(sepEvs([]int64{2}), entry, opts)
	if len(kept) != 1 || kept[0].Messages[0].Content != part1 {
		t.Fatalf("queued [2] with separator prompt: %+v", kept)
	}
	kept, _ = run(sepEvs([]int64{1}), entry, opts)
	if len(kept) != 1 || kept[0].Messages[0].Content != part2 {
		t.Fatalf("queued [1] with separator prompt: %+v", kept)
	}

	// an agent_message carrying handed files is not a text-only turn when internal is on
	o := opts
	o.IncludeInternal = true
	ag := []store.Event{
		ev("agent_message", map[string]any{"from": "other", "to": "c1", "kind": "task", "text": words("look", 30), "files": []any{"a.png"}}),
		ev("run_started", map[string]any{}),
		ev("assistant_text", map[string]any{"text": words("r", 30)}),
		ev("run_finished", map[string]any{"stop_reason": "end_turn"}),
	}
	if kept, dropped := run(ag, entry, o); len(kept) != 0 || dropped["attachment_turn"] != 1 {
		t.Fatalf("agent_message with files kept: kept %d dropped %v", len(kept), dropped)
	}
}

func TestTrainingJSONSecretAssignment(t *testing.T) {
	pw, ak, tk := "hunter2"+"secretpw", "abcdef"+"123456", "tokval"+"123456"
	blob, err := json.Marshal(map[string]string{"password": pw, "api_key": ak, "token": tk})
	if err != nil {
		t.Fatal(err)
	}
	in := string(blob) + "\nextra token = '" + tk + "'"
	out := redactText(in)
	for _, leak := range []string{pw, ak, tk} {
		if strings.Contains(out, leak) {
			t.Errorf("JSON assignment leaked %q in %q", leak, out)
		}
	}
	if !secretSurvives(in) {
		t.Errorf("raw JSON assignment did not trip secretSurvives: %q", in)
	}
	if secretSurvives(out) {
		t.Errorf("secretSurvives after redaction: %q", out)
	}
}

func trainingJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestTrainingAgentMessageRecipientOnly(t *testing.T) {
	entry := ExportEntry{ID: "c1", Project: "P", ModelID: "m1"}
	opts := DefaultTrainingOptions()
	opts.IncludeInternal = true
	// the sender-side copy (to != this chat) is not this chat's prompt
	evs := []store.Event{
		ev("agent_message", map[string]any{"from": "c1", "to": "other", "kind": "agent", "text": words("outbound", 30)}),
		ev("run_started", map[string]any{}),
		ev("assistant_text", map[string]any{"text": words("r", 30)}),
		ev("run_finished", map[string]any{"stop_reason": "end_turn"}),
	}
	if kept, _ := run(evs, entry, opts); len(kept) != 0 {
		t.Fatalf("sender-side agent_message paired: %+v", kept)
	}
	// a held note (starts_turn false) opens no prompt
	evs = []store.Event{
		ev("agent_message", map[string]any{"from": "other", "to": "c1", "kind": "agent", "starts_turn": false, "text": words("note", 30)}),
		ev("run_started", map[string]any{}),
		ev("assistant_text", map[string]any{"text": words("r", 30)}),
		ev("run_finished", map[string]any{"stop_reason": "end_turn"}),
	}
	if kept, _ := run(evs, entry, opts); len(kept) != 0 {
		t.Fatalf("held agent_message paired: %+v", kept)
	}
}

func TestTrainingInternalMessages(t *testing.T) {
	entry := ExportEntry{ID: "c1", Project: "P", ModelID: "m1"}
	evs := []store.Event{
		ev("agent_message", map[string]any{"from": "other", "to": "c1", "kind": "task", "text": words("task", 30)}),
		ev("run_started", map[string]any{}),
		ev("assistant_text", map[string]any{"text": words("r", 30)}),
		ev("run_finished", map[string]any{"stop_reason": "end_turn"}),
	}
	if kept, dropped := run(evs, entry, DefaultTrainingOptions()); len(kept) != 0 || dropped["internal_excluded"] != 1 {
		t.Fatalf("internal by default: kept %d dropped %v", len(kept), dropped)
	}
	opts := DefaultTrainingOptions()
	opts.IncludeInternal = true
	kept, _ := run(evs, entry, opts)
	if len(kept) != 1 || kept[0].Source.SourceKind != "agent_message" {
		t.Fatalf("internal opted in: %+v", kept)
	}
}

func TestTrainingRedaction(t *testing.T) {
	// assembled and low-entropy: a literal fake key trips the secret scan
	fakeKey := "sk-" + "test1234"
	bareKey := "ghp_" + strings.Repeat("a", 24) // (zero entropy: exercises the ghp_ shape, not a real key)
	in := "key api_key = \"" + fakeKey + "\" bare " + bareKey + " token: abcdefgh1234 Bearer tok-1234567890\n" +
		"-----BEGIN RSA PRIVATE KEY-----\nMIIfake\n-----END RSA PRIVATE KEY-----\n" +
		"file at /home/sb/work/secret.txt and /Users/alice/x and ids t387d1c4b6d " +
		"pv_0123abcd45 pj_89abcdef01 " +
		"hash 0123456789abcdef0123456789abcdef uuid 123e4567-e89b-12d3-a456-426614174000"
	out := redactText(in)
	for _, want := range []string{"<SECRET>", "<PATH>", "<ID>"} {
		if !strings.Contains(out, want) {
			t.Errorf("redacted text lacks %s: %q", want, out)
		}
	}
	for _, leak := range []string{"sk-test1234", bareKey, "abcdefgh1234", "tok-1234567890", "/home/sb", "/Users/alice", "t387d1c4b6d", "pv_0123abcd45", "pj_89abcdef01", "0123456789abcdef"} {
		if strings.Contains(out, leak) {
			t.Errorf("redaction leaked %q in %q", leak, out)
		}
	}
	if secretSurvives(out) {
		t.Errorf("secretSurvives after redaction")
	}
	if !secretSurvives("api_key = hunter2value") {
		t.Errorf("secretSurvives missed a raw assignment")
	}
}

func TestTrainingRedactionShapesAndAssignments(t *testing.T) {
	val := "abcdef" + "123456"
	cases := []string{
		"OPENAI_API_KEY=" + val,
		`{"access_token": "` + val + `"}`,
		"refresh_token=" + val,
		"secret_key = " + val,
		"password=abc",
		"glpat-" + val,
		"-----BEGIN OPENSSH PRIVATE KEY-----\nMIIfake\n",
		"-----BEGIN PGP PRIVATE KEY BLOCK-----\nMIIfake\n-----END PGP PRIVATE KEY BLOCK-----",
		"Authorization: Basic " + val,
		"https://user:" + val + "@example.com/path",
	}
	for _, in := range cases {
		if !secretSurvives(in) {
			t.Errorf("secretSurvives missed %q", in)
		}
		out := redactText(in)
		if !strings.Contains(out, "<SECRET>") {
			t.Errorf("no placeholder for %q: %q", in, out)
		}
		if secretSurvives(out) {
			t.Errorf("secretSurvives after redaction of %q: %q", in, out)
		}
		if strings.Contains(out, val) || strings.Contains(out, "MIIfake") || strings.Contains(out, "password=abc") {
			t.Errorf("redaction leaked %q: %q", in, out)
		}
	}
	if out := redactText("max_tokens = 5000"); out != "max_tokens = 5000" {
		t.Errorf("over-redacted a non-secret: %q", out)
	}
}

func TestTrainingRedactionUnclosedQuotesAndKeyPrefixes(t *testing.T) {
	val := "abcdef" + "123456"
	cases := []string{
		`password="` + val,
		`token='` + val,
		`export OPENAI_API_KEY="` + val,
		`sk_live_` + strings.Repeat("a", 24),
		`rk_live_` + strings.Repeat("b", 24),
		`hf_` + strings.Repeat("c", 34),
		`npm_` + strings.Repeat("d", 36),
	}
	for _, in := range cases {
		if !secretSurvives(in) {
			t.Errorf("secretSurvives missed %q", in)
		}
		out := redactText(in)
		if strings.Contains(out, val) || strings.Contains(out, "aaaa") || strings.Contains(out, "cccc") || strings.Contains(out, "dddd") {
			t.Errorf("redaction leaked %q: %q", in, out)
		}
		if !strings.Contains(out, "<SECRET>") || secretSurvives(out) {
			t.Errorf("bad redaction for %q: %q (surv=%v)", in, out, secretSurvives(out))
		}
	}
	if out := redactText(`password="two words" next`); out != `password="<SECRET>" next` {
		t.Errorf("closed multi-word quote over-consumed: %q", out)
	}
}

func TestTrainingOpenAIFunctionToolCallObject(t *testing.T) {
	obj := `{"type":"function","function":{"name":"bash","arguments":"{\"command\":\"ls\"}"}}`
	for _, s := range []string{obj, "[" + obj + "]"} {
		if !isToolCallJSON(s) {
			t.Errorf("isToolCallJSON missed %s", s)
		}
	}
	if isToolCallJSON(`{"type":"function","function":{"description":"about functions"}}`) {
		t.Error("non-call function object flagged as tool call")
	}
}

func TestTrainingRedactionMoreShapes(t *testing.T) {
	val := "abcdef" + "123456"
	cases := []string{
		"pwd=" + val,
		"--password " + val,
		"the password is " + val,
		"Cookie: session=" + val,
		"https://user:p@ss" + val + "@example.com/path",
		`D:\Users\alice\secret.txt`,
	}
	for _, in := range cases {
		if !strings.HasSuffix(in, `secret.txt`) && !secretSurvives(in) {
			t.Errorf("secretSurvives missed %q", in)
		}
		out := redactText(in)
		if secretSurvives(out) || strings.Contains(out, val) || strings.Contains(out, "p@ss") {
			t.Errorf("redaction leaked %q: %q", in, out)
		}
	}
	if out := redactText(`D:\Users\alice\secret.txt`); out != "<PATH>" {
		t.Errorf("windows path: %q", out)
	}
}

// near-dup lookup is indexed by shingle, so distinct prompts stay fast
func TestTrainingDedupDistinctPrompts(t *testing.T) {
	opts := DefaultTrainingOptions()
	var cands []trainingExample
	for i := 0; i < 2000; i++ {
		var prompt strings.Builder
		for w := 0; w < 40; w++ {
			if w > 0 {
				prompt.WriteByte(' ')
			}
			fmt.Fprintf(&prompt, "w%d_%d", i, w)
		}
		cands = append(cands, trainingExample{
			Messages: []trainingMessage{
				{Role: "user", Content: prompt.String()},
				{Role: "assistant", Content: words("r", 30)},
			},
			Source: trainingSource{ConversationID: "c", Model: "m", SourceKind: "user_chat"},
			convID: "c", project: "P", promptTok: 60, respTok: 30,
		})
	}
	if kept := filterExamples(cands, opts, map[string]int{}); len(kept) != 2000 {
		t.Fatalf("kept %d, want 2000 distinct prompts", len(kept))
	}
}

func TestTrainingLengthAndModelFilters(t *testing.T) {
	entry := ExportEntry{ID: "c1", Project: "P", ModelID: "m1"}
	opts := DefaultTrainingOptions()
	evs := []store.Event{
		ev("user_message", map[string]any{"text": words("p", 30)}),
		ev("run_started", map[string]any{}),
		ev("assistant_text", map[string]any{"text": "too short"}),
		ev("run_finished", map[string]any{"stop_reason": "end_turn"}),
	}
	if _, dropped := run(evs, entry, opts); dropped["response_too_short"] != 1 {
		t.Errorf("short response: %v", dropped)
	}
	good := []store.Event{
		ev("user_message", map[string]any{"text": words("p", 30)}),
		ev("run_started", map[string]any{}),
		ev("handoff", map[string]any{"from": "m1", "to": "m2"}),
		ev("assistant_text", map[string]any{"text": words("r", 30)}),
		ev("run_finished", map[string]any{"stop_reason": "end_turn"}),
	}
	if kept, _ := run(good, entry, opts); len(kept) != 1 || kept[0].Source.Model != "m2" {
		t.Fatalf("handoff model: %+v", kept)
	}
	// a turn before the handoff keeps the old model, not the chat's final one
	pre := []store.Event{
		ev("user_message", map[string]any{"text": words("before", 30)}),
		ev("run_started", map[string]any{}),
		ev("assistant_text", map[string]any{"text": words("r", 30)}),
		ev("run_finished", map[string]any{"stop_reason": "end_turn"}),
		ev("handoff", map[string]any{"from": "m1", "to": "m2"}),
		ev("user_message", map[string]any{"text": words("after", 30)}),
		ev("run_started", map[string]any{}),
		ev("assistant_text", map[string]any{"text": words("r", 30)}),
		ev("run_finished", map[string]any{"stop_reason": "end_turn"}),
	}
	if kept, _ := run(pre, ExportEntry{ID: "c1", Project: "P", ModelID: "m2"}, opts); len(kept) != 2 ||
		kept[0].Source.Model != "m1" || kept[1].Source.Model != "m2" {
		t.Fatalf("pre-handoff model: %+v", kept)
	}
	opts.ExcludeModels = []string{"m2"}
	if _, dropped := run(good, entry, opts); dropped["model_excluded"] != 1 {
		t.Errorf("excluded model: %v", dropped)
	}
	opts.ExcludeModels, opts.IncludeModels = nil, []string{"m1"}
	if _, dropped := run(good, entry, opts); dropped["model_excluded"] != 1 {
		t.Errorf("included-only model: %v", dropped)
	}
}

func TestTrainingDedup(t *testing.T) {
	entry := ExportEntry{ID: "c1", Project: "P", ModelID: "m1"}
	opts := DefaultTrainingOptions()
	one := func(prompt, resp string) []store.Event {
		return []store.Event{
			ev("user_message", map[string]any{"text": prompt}),
			ev("run_started", map[string]any{}),
			ev("assistant_text", map[string]any{"text": resp}),
			ev("run_finished", map[string]any{"stop_reason": "end_turn"}),
		}
	}
	p, r := words("dup", 30), words("ans", 30)
	var evs []store.Event
	evs = append(evs, one(p, r)...)
	evs = append(evs, one("  "+strings.ToUpper(p)+"  ", r)...) // same after normalisation
	kept, dropped := run(evs, entry, opts)
	if len(kept) != 1 || dropped["exact_duplicate"] != 1 {
		t.Fatalf("exact dedup: kept %d dropped %v", len(kept), dropped)
	}
	// near-duplicate: 200-word prompts differing in one word
	base := words("near", 200)
	alt := strings.Replace(base, "nearx1", "changed1", 1)
	var evs2 []store.Event
	evs2 = append(evs2, one(base, words("a1", 30))...)
	evs2 = append(evs2, one(alt, words("a2", 30))...)
	kept, dropped = run(evs2, entry, opts)
	if len(kept) != 1 || dropped["near_duplicate"] != 1 {
		t.Fatalf("near dedup: kept %d dropped %v", len(kept), dropped)
	}
}

func TestTrainingSplitDeterministicAndDisjoint(t *testing.T) {
	var exs []trainingExample
	for c := 0; c < 10; c++ {
		for k := 0; k < 2; k++ {
			exs = append(exs, trainingExample{
				Messages: []trainingMessage{{Role: "user", Content: words("c"+string(rune('0'+c))+"k"+string(rune('0'+k)), 30)},
					{Role: "assistant", Content: words("r", 30)}},
				Source: trainingSource{ConversationID: "conv" + string(rune('0'+c)), Model: "m", SourceKind: "user_chat"},
				convID: "conv" + string(rune('0'+c)), project: "P", promptTok: 30, respTok: 30,
			})
		}
	}
	opts := DefaultTrainingOptions()
	tr1, ev1 := splitExamples(exs, opts)
	tr2, ev2 := splitExamples(exs, opts)
	if len(tr1) != len(tr2) || len(ev1) != len(ev2) || len(ev1) == 0 || len(ev1) >= len(exs) {
		t.Fatalf("split sizes: %d/%d vs %d/%d", len(tr1), len(ev1), len(tr2), len(ev2))
	}
	for i := range tr1 {
		if tr1[i].Messages[0].Content != tr2[i].Messages[0].Content {
			t.Fatalf("split not deterministic")
		}
	}
	inTrain := map[string]bool{}
	for _, ex := range tr1 {
		inTrain[ex.convID] = true
	}
	for _, ex := range ev1 {
		if inTrain[ex.convID] {
			t.Fatalf("conversation %s in both splits", ex.convID)
		}
	}
}

// dedup is dataset-wide: the same prompt in two chats survives only once,
// so a duplicate can never be split into train and eval
func TestTrainingDedupAcrossChats(t *testing.T) {
	opts := DefaultTrainingOptions()
	one := func(id, prompt, resp string) []trainingExample {
		st := newStats(opts)
		cands, _ := trainingCandidates([]store.Event{
			ev("user_message", map[string]any{"text": prompt}),
			ev("run_started", map[string]any{}),
			ev("assistant_text", map[string]any{"text": resp}),
			ev("run_finished", map[string]any{"stop_reason": "end_turn"}),
		}, ExportEntry{ID: id, Project: "P", ModelID: "m"}, opts, st)
		return cands
	}
	var all []trainingExample
	for i, id := range []string{"c1", "c2", "c3"} {
		all = append(all, one(id, words("same", 30), words("ans", 30)+string(rune('0'+i)))...)
	}
	if kept := filterExamples(all, opts, map[string]int{}); len(kept) != 1 {
		t.Fatalf("kept %d, want 1 across chats", len(kept))
	}
}

func TestTrainingSplitMixedKindConversationStaysWhole(t *testing.T) {
	mk := func(kind string) trainingExample {
		return trainingExample{
			Messages: []trainingMessage{{Role: "user", Content: words("x"+kind, 30)}, {Role: "assistant", Content: words("y", 30)}},
			Source:   trainingSource{ConversationID: "mixed", Model: "m", SourceKind: kind},
			convID:   "mixed", project: "P", promptTok: 30, respTok: 30,
		}
	}
	opts := DefaultTrainingOptions()
	opts.EvalFrac = 0.5
	tr, ev := splitExamples([]trainingExample{mk("user_chat"), mk("agent_message")}, opts)
	if len(tr) != 2 || len(ev) != 0 {
		t.Fatalf("mixed conversation split: train %d eval %d", len(tr), len(ev))
	}
}

func TestValidateTrainingDataset(t *testing.T) {
	mk := func(conv, prompt, resp string) string {
		b, _ := json.Marshal(trainingExample{Messages: []trainingMessage{{Role: "user", Content: prompt}, {Role: "assistant", Content: resp}},
			Source: trainingSource{ConversationID: conv, Model: "m", SourceKind: "user_chat"}})
		return string(b) + "\n"
	}
	good := mk("c1", words("p", 30), words("r", 30))
	if err := ValidateTrainingDataset([]byte(good), []byte(mk("c2", words("q", 30), words("s", 30)))); err != nil {
		t.Fatalf("good files rejected: %v", err)
	}
	if err := ValidateTrainingDataset([]byte(good), []byte(good)); err == nil {
		t.Fatal("duplicate prompt / same conversation accepted")
	}
	if err := ValidateTrainingDataset([]byte(mk("c1", words("p", 30), `{"name":"bash","args":{}}`)), nil); err == nil {
		t.Fatal("tool-call JSON accepted")
	}
	if err := ValidateTrainingDataset([]byte(mk("c1", words("p", 30), "use api_key = hunter2value now")), nil); err == nil {
		t.Fatal("secret accepted")
	}
	if err := ValidateTrainingDataset([]byte("not json\n"), nil); err == nil {
		t.Fatal("invalid JSON accepted")
	}
	base := words("near", 200)
	alt := strings.Replace(base, "nearx1", "changed1", 1)
	if err := ValidateTrainingDataset([]byte(mk("c1", base, words("a", 30))), []byte(mk("c2", alt, words("b", 30)))); err == nil {
		t.Fatal("near-duplicate prompt across files accepted")
	}
	if err := ValidateTrainingDataset([]byte(mk("c1", words("p", 30), `{"tool_calls":[{"function":{"name":"bash","arguments":"{}"}}]}`)), nil); err == nil {
		t.Fatal("OpenAI-style tool_calls accepted")
	}
}
