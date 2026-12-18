package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

// Inside the encryption: a gzip-compressed tar. Its first entry is backup.json (Meta), so a
// reader learns the version before anything else; its last is manifest.json, every file's
// size and SHA-256, checked when the archive is read. Files to restore are under data/,
// at their place in the data directory.

const (
	MetaName     = "backup.json"
	ManifestName = "manifest.json"
	DataPrefix   = "data/"
	FormatV1     = 1
)

// Meta describes a backup.
type Meta struct {
	Format   int       `json:"format"`
	Created  time.Time `json:"created"`
	Build    string    `json:"build"`  // the Switchboard version that made it
	Schema   int       `json:"schema"` // its database schema version
	Hostname string    `json:"hostname,omitempty"`
	Projects int       `json:"projects"`
	Chats    int       `json:"chats"`
	// VaultKey: "external" when the vault key is kept out of the archive (the user exports
	// it by hand); empty for the older archives that carried it. VaultKeyID is the key's
	// fingerprint, for the restore to match the key it was given against.
	VaultKey   string `json:"vault_key,omitempty"`
	VaultKeyID string `json:"vault_key_id,omitempty"`
}

type ManifestEntry struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type Manifest struct {
	Build  string          `json:"build"`
	Schema int             `json:"schema"`
	Files  []ManifestEntry `json:"files"`
	Bytes  int64           `json:"bytes"`
}

// Writer writes an archive: Meta first, then files, then the manifest on Close.
type Writer struct {
	enc   io.WriteCloser
	gz    *gzip.Writer
	tw    *tar.Writer
	meta  Meta
	man   Manifest
	seen  map[string]bool
	Short []string // files that came out shorter than they were when added (padded)
}

// NewWriter starts an archive encrypted under key into w.
func NewWriter(w io.Writer, key []byte, meta Meta) (*Writer, error) {
	meta.Format = FormatV1
	enc, err := Encrypt(w, key, meta.Created)
	if err != nil {
		return nil, err
	}
	gz, _ := gzip.NewWriterLevel(enc, gzip.BestSpeed) // git packs are compressed already
	a := &Writer{enc: enc, gz: gz, tw: tar.NewWriter(gz), meta: meta, seen: map[string]bool{},
		man: Manifest{Build: meta.Build, Schema: meta.Schema, Files: []ManifestEntry{}}}
	b, _ := json.MarshalIndent(meta, "", "  ")
	if err := a.raw(MetaName, b); err != nil {
		return nil, err
	}
	return a, nil
}

func (a *Writer) raw(name string, b []byte) error {
	if err := a.tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(b)), Typeflag: tar.TypeReg, ModTime: a.meta.Created, Format: tar.FormatPAX}); err != nil {
		return err
	}
	_, err := a.tw.Write(b)
	return err
}

// Add writes a file of the data directory (rel is its path there, with slashes) from r,
// which must give size bytes. A file that ends early (changed while read) is padded with
// zeros and recorded in Short; the manifest has what was written.
func (a *Writer) Add(rel string, r io.Reader, size int64, mtime time.Time) error {
	name := DataPrefix + rel
	if err := checkName(name); err != nil {
		return err
	}
	if a.seen[name] {
		return fmt.Errorf("%s: added twice", rel)
	}
	a.seen[name] = true
	if err := a.tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: size, Typeflag: tar.TypeReg, ModTime: mtime, Format: tar.FormatPAX}); err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(a.tw, h), io.LimitReader(r, size))
	if err != nil {
		return fmt.Errorf("%s: %w", rel, err)
	}
	if n < size {
		a.Short = append(a.Short, rel)
		zeros := make([]byte, 32<<10)
		for left := size - n; left > 0; {
			k := min(left, int64(len(zeros)))
			if _, err := io.MultiWriter(a.tw, h).Write(zeros[:k]); err != nil {
				return err
			}
			left -= k
		}
	}
	a.man.Files = append(a.man.Files, ManifestEntry{Path: rel, Size: size, SHA256: hex.EncodeToString(h.Sum(nil))})
	a.man.Bytes += size
	return nil
}

// AddBytes adds a small file held in memory.
func (a *Writer) AddBytes(rel string, b []byte, mtime time.Time) error {
	return a.Add(rel, bytes.NewReader(b), int64(len(b)), mtime)
}

// Close writes the manifest and finishes the archive (the encryption's last chunk); it
// doesn't close the underlying writer.
func (a *Writer) Close() error {
	b, _ := json.Marshal(a.man)
	if err := a.raw(ManifestName, b); err != nil {
		return err
	}
	if err := a.tw.Close(); err != nil {
		return err
	}
	if err := a.gz.Close(); err != nil {
		return err
	}
	return a.enc.Close()
}

// Files is how many files were added so far, and their bytes.
func (a *Writer) Files() (int, int64) { return len(a.man.Files), a.man.Bytes }

// File is one file being read from an archive.
type File struct {
	Rel  string // path in the data directory
	Size int64
	R    io.Reader
}

// Read reads an archive, calling fn for each file (fn must read it or not; what it doesn't
// is read anyway, to check it). It checks every file against the manifest at the end, and
// that nothing is missing or extra. check, when given, can refuse the archive after reading
// Meta (a newer schema). Nothing read is trustworthy until Read returns nil.
func Read(r io.Reader, key []byte, check func(Meta) error, fn func(File) error) (Meta, *Manifest, error) {
	var meta Meta
	plain, _, err := Decrypt(r, key)
	if err != nil {
		return meta, nil, err
	}
	gz, err := gzip.NewReader(plain)
	if err != nil {
		return meta, nil, damaged(err)
	}
	tr := tar.NewReader(gz)
	hdr, err := tr.Next()
	if err != nil || hdr.Name != MetaName || hdr.Size > 1<<20 {
		return meta, nil, fmt.Errorf("%w: no description at its start", ErrDamaged)
	}
	if err := json.NewDecoder(tr).Decode(&meta); err != nil {
		return meta, nil, damaged(err)
	}
	if meta.Format != FormatV1 {
		return meta, nil, fmt.Errorf("this backup's format (%d) is newer than this Switchboard reads: update Switchboard first", meta.Format)
	}
	if check != nil {
		if err := check(meta); err != nil {
			return meta, nil, err
		}
	}
	got := map[string]ManifestEntry{}
	var man *Manifest
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return meta, nil, damaged(err)
		}
		if man != nil {
			return meta, nil, fmt.Errorf("%w: data after the manifest", ErrDamaged)
		}
		if hdr.Name == ManifestName {
			if hdr.Size > 256<<20 {
				return meta, nil, fmt.Errorf("%w: manifest too large", ErrDamaged)
			}
			man = &Manifest{}
			if err := json.NewDecoder(tr).Decode(man); err != nil {
				return meta, nil, damaged(err)
			}
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			return meta, nil, fmt.Errorf("%w: %q isn't a plain file", ErrDamaged, hdr.Name)
		}
		if err := checkName(hdr.Name); err != nil {
			return meta, nil, fmt.Errorf("%w: %v", ErrDamaged, err)
		}
		rel := hdr.Name[len(DataPrefix):]
		if _, dup := got[rel]; dup {
			return meta, nil, fmt.Errorf("%w: %s twice", ErrDamaged, rel)
		}
		h := sha256.New()
		body := io.TeeReader(tr, h)
		if fn != nil {
			if err := fn(File{Rel: rel, Size: hdr.Size, R: body}); err != nil {
				return meta, nil, err
			}
		}
		if _, err := io.Copy(io.Discard, body); err != nil { // what fn didn't read

			return meta, nil, damaged(err)
		}
		got[rel] = ManifestEntry{Path: rel, Size: hdr.Size, SHA256: hex.EncodeToString(h.Sum(nil))}
	}
	// the gzip and encryption must end cleanly too (a cut-off archive fails here)
	if _, err := io.Copy(io.Discard, gz); err != nil {
		return meta, nil, damaged(err)
	}
	if man == nil {
		return meta, nil, fmt.Errorf("%w: no manifest at its end (cut off?)", ErrDamaged)
	}
	if err := verifyManifest(man, got); err != nil {
		return meta, man, err
	}
	return meta, man, nil
}

func verifyManifest(man *Manifest, got map[string]ManifestEntry) error {
	if len(man.Files) != len(got) {
		return fmt.Errorf("%w: the manifest lists %d files, the archive has %d", ErrDamaged, len(man.Files), len(got))
	}
	for _, m := range man.Files {
		g, ok := got[m.Path]
		if !ok {
			return fmt.Errorf("%w: %s is missing", ErrDamaged, m.Path)
		}
		if g.Size != m.Size || g.SHA256 != m.SHA256 {
			return fmt.Errorf("%w: %s doesn't match the manifest", ErrDamaged, m.Path)
		}
	}
	return nil
}

func damaged(err error) error {
	if errors.Is(err, ErrDamaged) || errors.Is(err, ErrWrongKey) {
		return err
	}
	return fmt.Errorf("%w: %v", ErrDamaged, err)
}
