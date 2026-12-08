package backup

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

func encrypt(t *testing.T, key, plain []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := Encrypt(&buf, key, time.Unix(1700000000, 0))
	if err != nil {
		t.Fatal(err)
	}
	// odd write sizes, across chunk boundaries
	for p := plain; len(p) > 0; {
		n := min(len(p), 77777)
		if _, err := w.Write(p[:n]); err != nil {
			t.Fatal(err)
		}
		p = p[n:]
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func decrypt(key, ct []byte) ([]byte, error) {
	r, _, err := Decrypt(bytes.NewReader(ct), key)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

func TestEncryptRoundTrip(t *testing.T) {
	key := NewKey()
	for _, n := range []int{0, 1, chunkSize - 1, chunkSize, chunkSize + 1, 3*chunkSize + 12345} {
		plain := make([]byte, n)
		_, _ = rand.Read(plain)
		ct := encrypt(t, key, plain)
		got, err := decrypt(key, ct)
		if err != nil {
			t.Fatalf("%d bytes: %v", n, err)
		}
		if !bytes.Equal(got, plain) {
			t.Fatalf("%d bytes: round trip differs", n)
		}
		h, err := ReadHeader(bytes.NewReader(ct))
		if err != nil || h.Created.Unix() != 1700000000 {
			t.Fatalf("header: %v %v", h, err)
		}
	}
}

func TestEncryptTamper(t *testing.T) {
	key := NewKey()
	plain := make([]byte, 3*chunkSize+500)
	_, _ = rand.Read(plain)
	ct := encrypt(t, key, plain)
	full := chunkSize + tagSize
	chunk := func(i int) []byte { return ct[headerSize+i*full : min(headerSize+(i+1)*full, len(ct))] }

	cases := map[string][]byte{
		"truncated at a chunk boundary": ct[:headerSize+2*full],
		"truncated mid-chunk":           ct[:headerSize+full+1000],
		"last chunk dropped":            ct[:len(ct)-len(chunk(3))],
		"flipped byte":                  flip(ct, headerSize+full+10),
		"flipped header byte":           flip(ct, 15), // the creation time
		"flipped tag":                   flip(ct, len(ct)-1),
		"chunks reordered":              concat(ct[:headerSize], chunk(1), chunk(0), chunk(2), chunk(3)),
		"chunk repeated":                concat(ct[:headerSize], chunk(0), chunk(0), chunk(1), chunk(2), chunk(3)),
		"data after the end":            concat(ct, []byte("x")),
		"header only":                   ct[:headerSize],
	}
	for name, bad := range cases {
		if _, err := decrypt(key, bad); !errors.Is(err, ErrDamaged) {
			t.Errorf("%s: got %v, want ErrDamaged", name, err)
		}
	}
	if _, err := decrypt(NewKey(), ct); !errors.Is(err, ErrWrongKey) {
		t.Errorf("wrong key: %v", err)
	}
	if _, err := decrypt(key, []byte("not a backup at all, really")); !errors.Is(err, ErrFormat) {
		t.Errorf("garbage: %v", err)
	}
}

// A last chunk swapped for a full middle chunk (two archives' chunks at the same position)
// fails: the last flag is part of the nonce.
func TestEncryptLastFlag(t *testing.T) {
	key := NewKey()
	plain := make([]byte, 2*chunkSize) // the last chunk is full-size
	ct := encrypt(t, key, plain)
	// cut off the last chunk: the second-to-last (full, not last) now ends the stream
	cut := ct[:headerSize+chunkSize+tagSize]
	if _, err := decrypt(key, cut); !errors.Is(err, ErrDamaged) {
		t.Fatalf("got %v", err)
	}
}

func TestKeyText(t *testing.T) {
	k := NewKey()
	s := FormatKey(k)
	if !strings.HasPrefix(s, "sbk1-") || len(s) != 4+11*6 {
		t.Fatalf("format: %q", s)
	}
	for _, in := range []string{s, strings.ToLower(s), " " + strings.ReplaceAll(s, "-", " ") + "\n"} {
		got, err := ParseKey(in)
		if err != nil || !bytes.Equal(got, k) {
			t.Fatalf("parse %q: %v", in, err)
		}
	}
	typo := []byte(s)
	if typo[10] == 'A' {
		typo[10] = 'B'
	} else {
		typo[10] = 'A'
	}
	if _, err := ParseKey(string(typo)); err == nil {
		t.Fatal("a typo was accepted")
	}
	if _, err := ParseKey(s[:len(s)-3]); err == nil {
		t.Fatal("a short key was accepted")
	}
}

func flip(b []byte, i int) []byte {
	c := bytes.Clone(b)
	c[i] ^= 0x40
	return c
}

func concat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
