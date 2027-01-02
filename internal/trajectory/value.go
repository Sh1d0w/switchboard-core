package trajectory

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Value is a JSON value whose objects keep their keys' order (a Go map loses it, and a model
// writes its arguments in one).
type Value struct {
	Kind   Kind
	Text   string   // a String's value, or a Number as it was written
	Bool   bool     // a Bool's
	Keys   []string // an Object's, one per item
	Values []Value  // an Object's or an Array's items
}

type Kind byte

const (
	Null Kind = iota
	Bool
	Number
	String
	Array
	Object
)

// ParseObject reads one JSON object. A key given twice is refused: which one counts isn't known.
func ParseObject(raw []byte) (Value, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	v, err := readValue(dec)
	if err != nil {
		return Value{}, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return Value{}, errors.New("more than one JSON value")
	}
	if v.Kind != Object {
		return Value{}, errors.New("not a JSON object")
	}
	return v, nil
}

func readValue(dec *json.Decoder) (Value, error) {
	tok, err := dec.Token()
	if err != nil {
		return Value{}, err
	}
	switch t := tok.(type) {
	case nil:
		return Value{Kind: Null}, nil
	case bool:
		return Value{Kind: Bool, Bool: t}, nil
	case json.Number:
		return Value{Kind: Number, Text: t.String()}, nil
	case string:
		return Value{Kind: String, Text: t}, nil
	case json.Delim:
		v := Value{Kind: Array}
		if t == '{' {
			v.Kind = Object
		}
		seen := map[string]bool{}
		for dec.More() {
			if v.Kind == Object {
				k, err := dec.Token()
				if err != nil {
					return Value{}, err
				}
				key := k.(string)
				if seen[key] {
					return Value{}, fmt.Errorf("the key %q is given twice", key)
				}
				seen[key] = true
				v.Keys = append(v.Keys, key)
			}
			item, err := readValue(dec)
			if err != nil {
				return Value{}, err
			}
			v.Values = append(v.Values, item)
		}
		_, err := dec.Token() // (its end)
		return v, err
	}
	return Value{}, fmt.Errorf("unexpected %v", tok)
}

func (v Value) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	v.write(&b)
	return b.Bytes(), nil
}

func (v Value) write(b *bytes.Buffer) {
	switch v.Kind {
	case Null:
		b.WriteString("null")
	case Bool:
		fmt.Fprint(b, v.Bool)
	case Number:
		b.WriteString(v.Text)
	case String:
		writeString(b, v.Text)
	case Array:
		b.WriteByte('[')
		for i, x := range v.Values {
			if i > 0 {
				b.WriteByte(',')
			}
			x.write(b)
		}
		b.WriteByte(']')
	case Object:
		b.WriteByte('{')
		for i, x := range v.Values {
			if i > 0 {
				b.WriteByte(',')
			}
			writeString(b, v.Keys[i])
			b.WriteByte(':')
			x.write(b)
		}
		b.WriteByte('}')
	}
}

func writeString(b *bytes.Buffer, s string) {
	enc := json.NewEncoder(b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	b.Truncate(b.Len() - 1) // (Encode's newline)
}

// Strings calls f with every string in v, keys included.
func (v Value) Strings(f func(string)) {
	if v.Kind == String {
		f(v.Text)
	}
	for _, k := range v.Keys {
		f(k)
	}
	for _, x := range v.Values {
		x.Strings(f)
	}
}
