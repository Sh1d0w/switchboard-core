package core

import "testing"

// Review M4: a control plane that isn't a development build wants exactly its own build from
// its machines; "dev" matches any only on a development control plane.
func TestSameBuild(t *testing.T) {
	old := Build
	t.Cleanup(func() { Build = old })
	for _, c := range []struct {
		build, other string
		want         bool
	}{
		{"0.2.0", "0.2.0", true},
		{"0.2.0", "dev", false},
		{"0.2.0", "0.2.0+local", false},
		{"0.2.0+local", "dev", false},
		{"dev", "0.2.0", true},
		{"dev", "dev", true},
		{"0.2.1-dev.3+gabcdef0", "dev", true},
		{"0.2.1-dev.3+gabcdef0", "0.2.1-dev.4+g1234567", false},
		{"0.2.1-dev.3+gabcdef0", "0.2.1-dev.3+gabcdef0", true},
	} {
		Build = c.build
		if SameBuild(c.other) != c.want {
			t.Errorf("Build %s, machine %s: %v", c.build, c.other, !c.want)
		}
	}
}
