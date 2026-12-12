package setup

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// SetDaemonKey sets one top-level key of a Docker daemon.json (/etc/docker/daemon.json) to
// value, keeping every other key, in its order, with its value as written (only the layout
// changes: two-space indents). An empty file is an empty object. It reports whether anything
// changed; a file that isn't a JSON object is an error, and the caller leaves it alone.
// setup-host.sh turns on live-restore with it (`swbctl docker-config`).
func SetDaemonKey(b []byte, key string, value any) ([]byte, bool, error) {
	val, err := json.Marshal(value)
	if err != nil {
		return nil, false, err
	}
	type kv struct {
		k string
		v json.RawMessage
	}
	var keys []kv
	if len(bytes.TrimSpace(b)) > 0 {
		d := json.NewDecoder(bytes.NewReader(b))
		d.UseNumber()
		if t, err := d.Token(); err != nil || t != json.Delim('{') {
			return nil, false, errors.New("it isn't a JSON object")
		}
		seen := map[string]bool{}
		for d.More() {
			t, err := d.Token()
			if err != nil {
				return nil, false, fmt.Errorf("it isn't valid JSON (%v)", err)
			}
			k, ok := t.(string)
			if !ok {
				return nil, false, errors.New("it isn't valid JSON")
			}
			var v json.RawMessage
			if err := d.Decode(&v); err != nil {
				return nil, false, fmt.Errorf("it isn't valid JSON (%v)", err)
			}
			if seen[k] { // (Docker refuses a file with a key twice)
				return nil, false, fmt.Errorf("it has %q twice", k)
			}
			seen[k] = true
			keys = append(keys, kv{k, v})
		}
		if t, err := d.Token(); err != nil || t != json.Delim('}') {
			return nil, false, errors.New("it isn't valid JSON")
		}
		if _, err := d.Token(); err != io.EOF {
			return nil, false, errors.New("it has more after its JSON object")
		}
	}
	changed := true
	found := false
	for i := range keys {
		if keys[i].k == key {
			found = true
			// (the same JSON value, not one that prints alike: "true" in quotes isn't true,
			// and Docker refuses it)
			var a, c bytes.Buffer
			if json.Compact(&a, keys[i].v) == nil && json.Compact(&c, val) == nil && bytes.Equal(a.Bytes(), c.Bytes()) {
				changed = false
			}
			keys[i].v = val
		}
	}
	if !found {
		keys = append(keys, kv{key, val})
	}
	if !changed {
		return b, false, nil
	}
	var out bytes.Buffer
	out.WriteString("{")
	for i, e := range keys {
		if i > 0 {
			out.WriteString(",")
		}
		kb, _ := json.Marshal(e.k)
		var vb bytes.Buffer
		if err := json.Indent(&vb, e.v, "  ", "  "); err != nil {
			return nil, false, err
		}
		fmt.Fprintf(&out, "\n  %s: %s", kb, vb.Bytes())
	}
	out.WriteString("\n}\n")
	return out.Bytes(), true, nil
}
