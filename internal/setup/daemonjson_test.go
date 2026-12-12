package setup

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSetDaemonKey(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
		changed        bool
		err            string
	}{
		{"none", "", "{\n  \"live-restore\": true\n}\n", true, ""},
		{"empty object", "{}", "{\n  \"live-restore\": true\n}\n", true, ""},
		{"keeps the others in order", `{"log-driver":"local","registry-mirrors":["https://m.example"],"default-address-pools":[{"base":"10.10.0.0/16","size":24}],"x":1.50}`,
			"{\n  \"log-driver\": \"local\",\n  \"registry-mirrors\": [\n    \"https://m.example\"\n  ],\n  \"default-address-pools\": [\n    {\n      \"base\": \"10.10.0.0/16\",\n      \"size\": 24\n    }\n  ],\n  \"x\": 1.50,\n  \"live-restore\": true\n}\n", true, ""},
		{"off turned on in place", `{"a":1,"live-restore":false,"b":2}`, "{\n  \"a\": 1,\n  \"live-restore\": true,\n  \"b\": 2\n}\n", true, ""},
		{"already on: untouched", `{ "live-restore" : true }`, `{ "live-restore" : true }`, false, ""},
		{"on in quotes isn't on", `{"live-restore":"true"}`, "{\n  \"live-restore\": true\n}\n", true, ""},
		{"on, spaced out: untouched", "{\"live-restore\":\n true}", "{\"live-restore\":\n true}", false, ""},
		{"not JSON", `{"a":1,}`, "", false, "valid JSON"},
		{"an array", `[1]`, "", false, "JSON object"},
		{"comments", "// mine\n{}", "", false, "JSON object"},
		{"twice", `{"a":1,"a":2}`, "", false, "twice"},
		{"trailing", `{} {}`, "", false, "more after"},
	} {
		got, changed, err := SetDaemonKey([]byte(tc.in), "live-restore", true)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: %v", tc.name, err)
			}
			continue
		}
		if err != nil || changed != tc.changed || string(got) != tc.want {
			t.Errorf("%s: %v %v\n%s", tc.name, err, changed, got)
		}
		if changed && !json.Valid(got) {
			t.Errorf("%s: not JSON", tc.name)
		}
	}
}
