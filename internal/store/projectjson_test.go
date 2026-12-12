package store

import (
	"encoding/json"
	"strings"
	"testing"
)

// A project's Docker setting reads as its effective value, with whether it's the default.
func TestProjectDockerJSON(t *testing.T) {
	for _, tc := range []struct{ stored, want string }{
		{"", `"docker":"on"`}, {"on", `"docker":"on"`}, {"off", `"docker":"off"`},
	} {
		b, err := json.Marshal(&Project{ID: "pj_1", Name: "x", Docker: tc.stored})
		if err != nil {
			t.Fatal(err)
		}
		def := `"docker_default":` + map[bool]string{true: "true", false: "false"}[tc.stored == ""]
		if !strings.Contains(string(b), tc.want) || !strings.Contains(string(b), def) || !strings.Contains(string(b), `"name":"x"`) {
			t.Fatalf("%q: %s", tc.stored, b)
		}
		var back Project
		if err := json.Unmarshal(b, &back); err != nil || back.Docker != tc.stored || back.Name != "x" {
			t.Fatalf("back: %+v %v", back, err)
		}
		b2, _ := json.Marshal(Project{Docker: tc.stored}) // (a value, not a pointer: the same)
		if !strings.Contains(string(b2), tc.want) {
			t.Fatalf("value: %s", b2)
		}
	}
}
