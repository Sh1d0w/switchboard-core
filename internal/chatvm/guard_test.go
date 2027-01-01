package chatvm

import "testing"

func TestAsksPrivileged(t *testing.T) {
	yes := `{"Image":"x","HostConfig":{"Privileged":true}}`
	for _, c := range []struct {
		method, uri, body string
		want              bool
	}{
		{"POST", "/v1.57/containers/create?name=x", yes, true},
		{"POST", "/containers/create", yes, true},
		{"POST", "/v1.57/containers/create", `{"Image":1,"HostConfig":{"Privileged":true}}`, true},
		{"POST", "/v1.57/containers/create", `{"Image":"x","HostConfig":{"Privileged":false}}`, false},
		{"POST", "/v1.57/containers/create", `{"Image":"x"}`, false},
		{"POST", "/v1.57/containers/create", ``, false},
		{"POST", "/v1.57/containers/x/start", yes, false},
		{"GET", "/v1.57/containers/create", yes, false},
	} {
		if got := asksPrivileged(c.method, c.uri, []byte(c.body)); got != c.want {
			t.Errorf("%s %s %s: %v", c.method, c.uri, c.body, got)
		}
	}
}
