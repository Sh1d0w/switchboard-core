// Package backup makes and reads Switchboard's encrypted backups: a tar archive of the
// control plane's state, gzip-compressed, then encrypted in chunks, and kept on
// S3-compatible storage. It knows nothing of the engine: core decides what goes in, and
// this package only formats, encrypts, checks and stores it.
package backup

import (
	"bufio"
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// The format (version 1):
//
//	header  "SBBACKUP" | version 1 | kdf 1 | log2(chunk size) | 0 | created (unix s, u64) | key id (8) | salt (32)
//	chunks  AES-256-GCM(chunk) under a key derived for this archive, each a full chunk but
//	        the last; nonce = 11-byte big-endian chunk counter | 1 if last else 0
//
// The header is the associated data of every chunk, so none of it can be changed. The
// counter and the last-chunk flag in the nonce make reordered, dropped, repeated or cut-off
// chunks fail to decrypt (the STREAM construction): a reader accepts the end of the data
// only after a chunk sealed as the last one.
//
// The key is a random 256-bit recovery key (shown once to the user, kept by the control
// plane), so no password hashing is needed: each archive's data key is HKDF-SHA256 of it
// with the archive's random salt, and the key id (HKDF with no salt) tells a wrong key from
// a damaged file.

const (
	magic      = "SBBACKUP"
	version    = 1
	kdfHKDF    = 1
	chunkLog2  = 20 // 1 MiB of plaintext per chunk
	chunkSize  = 1 << chunkLog2
	headerSize = 8 + 4 + 8 + 8 + 32
	tagSize    = 16
)

var (
	ErrWrongKey = errors.New("this backup was made with another key")
	ErrDamaged  = errors.New("the backup is damaged or was changed (it doesn't decrypt)")
	ErrFormat   = errors.New("not a Switchboard backup")
)

// KeySize is the length of a recovery key.
const KeySize = 32

// NewKey makes a random recovery key.
func NewKey() []byte {
	k := make([]byte, KeySize)
	if _, err := rand.Read(k); err != nil {
		panic(err) // crypto/rand doesn't fail on Linux
	}
	return k
}

var keyEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// FormatKey writes a key as text to keep: "sbk1-" and 11 groups of five letters and digits,
// with a checksum so a mistyped key is caught before anything is downloaded.
func FormatKey(k []byte) string {
	sum := sha256.Sum256(k)
	s := keyEncoding.EncodeToString(append(append([]byte{}, k...), sum[:2]...))
	var b strings.Builder
	b.WriteString("sbk1")
	for i := 0; i < len(s); i += 5 {
		b.WriteByte('-')
		b.WriteString(s[i:min(i+5, len(s))])
	}
	return b.String()
}

// ParseKey reads a key written by FormatKey, forgiving case, spaces and dashes.
func ParseKey(s string) ([]byte, error) {
	s = strings.ToUpper(strings.NewReplacer("-", "", " ", "", "\n", "", "\t", "").Replace(strings.TrimSpace(s)))
	s, ok := strings.CutPrefix(s, "SBK1")
	if !ok {
		return nil, errors.New("a backup key starts with sbk1-")
	}
	b, err := keyEncoding.DecodeString(s)
	if err != nil || len(b) != KeySize+2 {
		return nil, errors.New("that isn't a whole backup key (check for a missing or extra character)")
	}
	k := b[:KeySize]
	sum := sha256.Sum256(k)
	if subtle.ConstantTimeCompare(sum[:2], b[KeySize:]) != 1 {
		return nil, errors.New("that backup key has a typo (its checksum doesn't match)")
	}
	return k, nil
}

// KeyID is a short public fingerprint of a key (it reveals nothing of the key).
func KeyID(k []byte) []byte {
	id, err := hkdf.Key(sha256.New, k, nil, "switchboard backup key id", 8)
	if err != nil {
		panic(err)
	}
	return id
}

// Header is what the start of an archive says about it.
type Header struct {
	Created time.Time
	KeyID   []byte
	salt    []byte
	raw     []byte
}

func dataKey(k, salt []byte) (cipher.AEAD, error) {
	dk, err := hkdf.Key(sha256.New, k, salt, "switchboard backup v1 data", 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(dk)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func nonce(counter uint64, last bool) []byte {
	n := make([]byte, 12)
	binary.BigEndian.PutUint64(n[3:11], counter) // 88-bit counter; the top 3 bytes stay 0
	if last {
		n[11] = 1
	}
	return n
}

// encWriter encrypts what is written to it; Close seals the last chunk.
type encWriter struct {
	w       io.Writer
	aead    cipher.AEAD
	ad      []byte
	buf     []byte
	counter uint64
	closed  bool
}

// Encrypt returns a writer that encrypts into w under key k. Close must be called; it
// doesn't close w.
func Encrypt(w io.Writer, k []byte, created time.Time) (io.WriteCloser, error) {
	if len(k) != KeySize {
		return nil, errors.New("backup key: wrong size")
	}
	salt := make([]byte, 32)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	h := make([]byte, 0, headerSize)
	h = append(h, magic...)
	h = append(h, version, kdfHKDF, chunkLog2, 0)
	h = binary.BigEndian.AppendUint64(h, uint64(created.Unix()))
	h = append(h, KeyID(k)...)
	h = append(h, salt...)
	aead, err := dataKey(k, salt)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(h); err != nil {
		return nil, err
	}
	return &encWriter{w: w, aead: aead, ad: h, buf: make([]byte, 0, chunkSize+tagSize)}, nil
}

func (e *encWriter) Write(p []byte) (int, error) {
	if e.closed {
		return 0, errors.New("write after close")
	}
	n := len(p)
	for len(p) > 0 {
		if len(e.buf) == chunkSize { // a full chunk with more after it: not the last
			if err := e.seal(false); err != nil {
				return n - len(p), err
			}
		}
		k := min(chunkSize-len(e.buf), len(p))
		e.buf = append(e.buf, p[:k]...)
		p = p[k:]
	}
	return n, nil
}

func (e *encWriter) seal(last bool) error {
	out := e.aead.Seal(e.buf[:0], nonce(e.counter, last), e.buf, e.ad)
	e.counter++
	_, err := e.w.Write(out)
	e.buf = e.buf[:0]
	return err
}

func (e *encWriter) Close() error {
	if e.closed {
		return nil
	}
	e.closed = true
	return e.seal(true)
}

// ReadHeader reads an archive's header.
func ReadHeader(r io.Reader) (*Header, error) {
	h := make([]byte, headerSize)
	if _, err := io.ReadFull(r, h); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, ErrFormat
		}
		return nil, err
	}
	if string(h[:8]) != magic {
		return nil, ErrFormat
	}
	if h[8] != version || h[9] != kdfHKDF || h[10] != chunkLog2 {
		return nil, fmt.Errorf("this backup's format (version %d) is newer than this Switchboard reads: update Switchboard first", h[8])
	}
	return &Header{Created: time.Unix(int64(binary.BigEndian.Uint64(h[12:20])), 0).UTC(), KeyID: h[20:28], salt: h[28:60], raw: h}, nil
}

// decReader decrypts chunk by chunk, failing on anything out of order, changed or cut off.
type decReader struct {
	r       *bufio.Reader
	aead    cipher.AEAD
	ad      []byte
	buf     []byte // ciphertext of one chunk
	plain   []byte // what's left of the current chunk
	counter uint64
	done    bool // the last chunk was read
	err     error
}

// Decrypt reads an archive's header from r and returns a reader of its plaintext. It
// returns ErrWrongKey early when the key doesn't match the one the archive was made with.
func Decrypt(r io.Reader, k []byte) (io.Reader, *Header, error) {
	h, err := ReadHeader(r)
	if err != nil {
		return nil, nil, err
	}
	if subtle.ConstantTimeCompare(h.KeyID, KeyID(k)) != 1 {
		return nil, h, ErrWrongKey
	}
	aead, err := dataKey(k, h.salt)
	if err != nil {
		return nil, h, err
	}
	return &decReader{r: bufio.NewReaderSize(r, 64<<10), aead: aead, ad: h.raw, buf: make([]byte, chunkSize+tagSize)}, h, nil
}

func (d *decReader) Read(p []byte) (int, error) {
	for len(d.plain) == 0 {
		if d.err != nil {
			return 0, d.err
		}
		if d.done {
			return 0, io.EOF
		}
		d.err = d.next()
	}
	n := copy(p, d.plain)
	d.plain = d.plain[n:]
	return n, nil
}

func (d *decReader) next() error {
	n, err := io.ReadFull(d.r, d.buf)
	last := false
	switch {
	case err == nil: // a full chunk: the last if nothing follows
		if _, perr := d.r.Peek(1); errors.Is(perr, io.EOF) {
			last = true
		} else if perr != nil {
			return perr
		}
	case errors.Is(err, io.ErrUnexpectedEOF):
		last = true
	case errors.Is(err, io.EOF):
		return fmt.Errorf("%w: it ends early (cut off)", ErrDamaged)
	default:
		return err
	}
	plain, oerr := d.aead.Open(d.buf[:0], nonce(d.counter, last), d.buf[:n], d.ad)
	if oerr != nil {
		if last {
			return fmt.Errorf("%w: it ends early (cut off) or was changed", ErrDamaged)
		}
		return ErrDamaged
	}
	d.counter++
	d.plain = plain
	d.done = last
	return nil
}

// Equal compares two keys in constant time.
func Equal(a, b []byte) bool { return len(a) == len(b) && subtle.ConstantTimeCompare(a, b) == 1 }

// Sniff reports whether b starts like a Switchboard backup.
func Sniff(b []byte) bool { return bytes.HasPrefix(b, []byte(magic)) }
