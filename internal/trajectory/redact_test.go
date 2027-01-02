package trajectory

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestJSONSecretAssignment(t *testing.T) {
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

func TestRedaction(t *testing.T) {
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

func TestRedactionShapesAndAssignments(t *testing.T) {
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

func TestRedactionUnclosedQuotesAndKeyPrefixes(t *testing.T) {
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

func TestRedactionMoreShapes(t *testing.T) {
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

// canary is a made-up secret the server knows, so its shape says nothing.
const canary = "plain-canary-value"

func testRedactor() Redactor {
	return Redactor{Known: func(s string) string { return strings.ReplaceAll(s, canary, recordMark) }}
}

func toolRow(args, output string) *Trajectory {
	t := &Trajectory{Schema: Schema, Version: Version, TaskID: "task_1", AttemptID: "attempt_1", FamilyID: "family_1", Split: Unassigned, Model: "m",
		Messages: []Message{{Role: "user", Origin: "user", Content: "Set the service up"},
			{Role: "assistant", ToolCalls: []ToolCall{{ID: "call_1", Name: "deploy", Arguments: json.RawMessage(args)}}},
			{Role: "tool", ToolCallID: "call_1", Content: output},
			{Role: "assistant", Content: "It's up."}},
		Turns: []Turn{{First: 0, End: 4, StopReason: "end_turn"}}, Outcome: Outcome{Completed: true, StopReason: "end_turn"}}
	t.SetFidelity()
	return t
}

func TestRedactArguments(t *testing.T) {
	r := testRedactor()
	for name, c := range map[string]struct{ args, want string }{
		"a secret's own argument": {`{"z":1,"password":"x1","a":"b"}`, `{"z":1,"password":"<SECRET>","a":"b"}`},
		"nested under one":        {`{"env":{"API_KEY":["x1",2]}}`, `{"env":{"API_KEY":["<SECRET>","<SECRET>"]}}`},
		"a name and its value":    {`{"env":[{"name":"DB_PASSWORD","value":"x1"}]}`, `{"env":[{"name":"DB_PASSWORD","value":"<SECRET>"}]}`},
		"a flag and its value":    {`{"argv":["login","--token","x1","ok"]}`, `{"argv":["login","--token","<SECRET>","ok"]}`},
		"a known value":           {`{"text":"say ` + canary + `"}`, `{"text":"say <SECRET>"}`},
		"a known value in a key":  {`{"` + canary + `":1}`, `{"<SECRET>":1}`},
		"a home path and an id":   {`{"filePath":"/home/ana/x.go","chat":"t0123456789"}`, `{"filePath":"<PATH>","chat":"<ID>"}`},
		"nothing":                 {`{"max_tokens":5,"b":"<a>","c":null}`, `{"max_tokens":5,"b":"<a>","c":null}`},
	} {
		row := toolRow(c.args, "ok")
		if c.args != c.want && !r.SecretSurvives(row) && !strings.Contains(name, "home") {
			t.Errorf("%s: the gate takes it unredacted", name)
		}
		r.Redact(row)
		row.SetFidelity()
		if got := string(row.Messages[1].ToolCalls[0].Arguments); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
		if changed := row.Fidelity.Level == Degraded; changed != (c.args != c.want) {
			t.Errorf("%s: fidelity %+v", name, row.Fidelity)
		}
		if r.SecretSurvives(row) {
			t.Errorf("%s: the gate refuses it redacted", name)
		}
	}
}

func TestRedactResultsAndNotes(t *testing.T) {
	r := testRedactor()
	row := toolRow(`{}`, `done <switchboard-note key="0a1b2c3d4e5f">as `+canary+`</switchboard-note>`)
	r.Redact(row)
	row.SetFidelity()
	if got := row.Messages[2].Content; got != `done <switchboard-note key="<ID>">as <SECRET></switchboard-note>` {
		t.Errorf("result: %s", got)
	}
	if row.Fidelity.Level != Full { // (a result is input: the model didn't write it)
		t.Errorf("fidelity %+v", row.Fidelity)
	}
	row = toolRow(`{"t0123456789":1,"t9876543210":2}`, "ok") // (both become <ID>)
	r.Redact(row)
	row.SetFidelity()
	if row.Messages[1].ToolCalls[0].Arguments != nil || row.Fidelity.Level != Degraded {
		t.Errorf("two keys made one: %s %+v", row.Messages[1].ToolCalls[0].Arguments, row.Fidelity)
	}
}

// The gate looks in every string of a row, and knows shapes the redaction doesn't.
func TestSecretGate(t *testing.T) {
	r := testRedactor()
	shape := "dop_v1_" + strings.Repeat("a", 40)
	for name, plant := range map[string]func(*Trajectory){
		"an argument":        func(x *Trajectory) { x.Messages[1].ToolCalls[0].Arguments = json.RawMessage(`{"a":["` + shape + `"]}`) },
		"an argument's name": func(x *Trajectory) { x.Messages[1].ToolCalls[0].Arguments = json.RawMessage(`{"` + shape + `":1}`) },
		"a tool's name":      func(x *Trajectory) { x.Messages[1].ToolCalls[0].Name = canary },
		"a result":           func(x *Trajectory) { x.Messages[2].Content = "got " + shape },
		"a prompt":           func(x *Trajectory) { x.Messages[0].Content = "use " + shape },
		"an answer":          func(x *Trajectory) { x.Messages[3].Content = "it is " + shape },
		"reasoning":          func(x *Trajectory) { x.Messages[3].Reasoning = "it is " + shape },
		"a tool's schema": func(x *Trajectory) {
			x.Tools = []Tool{{Name: "a", Parameters: json.RawMessage(`{"d":"` + shape + `"}`)}}
		},
		"the model": func(x *Trajectory) { x.Model = canary },
	} {
		row := toolRow(`{"a":1}`, "ok")
		if r.SecretSurvives(row) {
			t.Fatal("a clean row is refused")
		}
		plant(row)
		if !r.SecretSurvives(row) {
			t.Errorf("not found in %s", name)
		}
	}
}

// A secret stays one in JSON that is itself in a string, however often.
func TestRedactEscaped(t *testing.T) {
	quote := func(s string) string {
		b, _ := json.Marshal(s)
		return string(b)
	}
	home := `C:\Users\mia\key.txt`
	for name, text := range map[string]string{
		"json":            `{"user":"mia","password":"Probe-1 and \"more\" of it","n":1}`,
		"a header":        `{"Authorization":"Basic UHJvYmUtMQ=="}`,
		"after a break":   "export A=1\nghp_Probe1Probe1Probe1Probe1Probe1Probe1\nBearer Probe-1-abcdefgh",
		"a flag":          `login --token "Probe-1 x" --user mia`,
		"prose":           `the password is 'Probe-1 x'`,
		"no quotes":       `{"token":Probe-1}`,
		"a note's key":    `<switchboard-note key="Probe-1">`,
		"a windows home":  home,
		"unclosed":        `{"api_key":"Probe-1 x`,
		"an assignment":   `API_KEY='Probe-1 x' run`,
		"two, one hidden": `{"token":"<SECRET>","secret":"Probe-1"}`,
	} {
		for depth := range 4 {
			got := Redactor{}.Text(text)
			if strings.Contains(got, "Probe") || strings.Contains(got, "Users") || strings.Contains(got, "more") {
				t.Errorf("%s, in %d strings: %s", name, depth, got)
			}
			if again := (Redactor{}).Text(got); again != got || secretSurvives(got) {
				t.Errorf("%s, in %d strings: not done after once: %s then %s", name, depth, got, again)
			}
			if name != "a windows home" && name != "a note's key" && !secretSurvives(text) {
				t.Errorf("%s, in %d strings: the gate takes %s", name, depth, text)
			}
			text = quote(text)
		}
	}
	in := quote(`{"password":"Probe-1","path":"/home/mia/a","n":1}`)
	if got, want := (Redactor{}).Text(in), quote(`{"password":"<PW>","path":"<P>","n":1}`); got != strings.NewReplacer(`\u003cPW\u003e`, "<SECRET>", `\u003cP\u003e`, "<PATH>").Replace(want) {
		t.Errorf("the text around it changed: %s", got)
	}
}
