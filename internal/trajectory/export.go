package trajectory

import (
	"archive/zip"
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
)

// The export's files in its zip.
const (
	RowsPath     = "training/trajectories.jsonl"
	ManifestPath = "training/manifest.json"
	StatsPath    = "training/stats.json"
)

// Manifest is ManifestPath.
type Manifest struct {
	Schema       string         `json:"schema"`
	Version      int            `json:"version"`
	Server       string         `json:"server"`
	Trajectories File           `json:"trajectories"`
	Split        Split          `json:"split"`
	Fidelity     map[string]int `json:"fidelity"` // level -> rows
}

type File struct {
	Path   string `json:"path"`
	Rows   int    `json:"rows"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// ReadExport reads a downloaded export's trajectories, calling each (if any) with every row, and
// checks them: each row's shape, that no secret's shape is in one, that no family is in two
// splits, and the manifest's counts and checksums. An export that couldn't be split is valid: its
// manifest's Split.Error says so.
func ReadExport(z *zip.Reader, each func(*Trajectory) error) (*Manifest, error) {
	m := &Manifest{}
	f, err := z.Open(ManifestPath)
	if err != nil {
		return nil, fmt.Errorf("no training export in this zip: %w", err)
	}
	err = json.NewDecoder(f).Decode(m)
	f.Close()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", ManifestPath, err)
	}
	if m.Schema != Schema || m.Version != Version {
		return nil, fmt.Errorf("%s: schema %q version %d: this reads %s version %d", ManifestPath, m.Schema, m.Version, Schema, Version)
	}
	if f, err = z.Open(m.Trajectories.Path); err != nil {
		return nil, err
	}
	defer f.Close()

	got := Manifest{Schema: m.Schema, Version: m.Version, Server: m.Server, Fidelity: map[string]int{}, Trajectories: File{Path: m.Trajectories.Path},
		Split: Split{Unit: m.Split.Unit, Seed: m.Split.Seed, EvalFrac: m.Split.EvalFrac, Error: m.Split.Error}}
	all, train, validation := sha256.New(), sha256.New(), sha256.New()
	families, attempts := map[string]string{}, map[string]bool{}
	in := bufio.NewReader(f)
	for {
		line, err := in.ReadBytes('\n')
		if err == io.EOF && len(line) == 0 {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("row %d: %w", got.Trajectories.Rows+1, err)
		}
		t, err := parseRow(line)
		if err != nil {
			return nil, fmt.Errorf("row %d: %w", got.Trajectories.Rows+1, err)
		}
		if attempts[t.AttemptID] {
			return nil, fmt.Errorf("row %d: %s is there twice", got.Trajectories.Rows+1, t.AttemptID)
		}
		attempts[t.AttemptID] = true
		split, known := families[t.FamilyID]
		if known && split != t.Split {
			return nil, fmt.Errorf("%s is in both %s and %s", t.FamilyID, split, t.Split)
		}
		families[t.FamilyID] = t.Split
		got.Trajectories.Rows++
		got.Trajectories.Bytes += int64(len(line))
		got.Fidelity[t.Fidelity.Level]++
		all.Write(line)
		part, sum := &got.Split.Train, train
		switch t.Split {
		case Validation:
			part, sum = &got.Split.Validation, validation
		case Unassigned:
			got.Split.Unassigned++
			part = nil
		}
		if part != nil {
			part.Rows++
			sum.Write(line)
			if !known {
				part.Families++
			}
		}
		if each != nil {
			if err := each(t); err != nil {
				return nil, err
			}
		}
	}
	got.Trajectories.SHA256, got.Split.Train.SHA256, got.Split.Validation.SHA256 = digest(all), digest(train), digest(validation)
	if got.Trajectories != m.Trajectories || got.Split != m.Split || !maps.Equal(got.Fidelity, m.Fidelity) {
		return nil, fmt.Errorf("the manifest doesn't match the rows: it has %+v %+v %v, they have %+v %+v %v",
			m.Trajectories, m.Split, m.Fidelity, got.Trajectories, got.Split, got.Fidelity)
	}
	if s := m.Split; s.Error == "" && (s.Unassigned > 0 || s.Train.Rows == 0 || s.EvalFrac > 0 && s.Validation.Rows == 0) {
		return nil, errors.New("train or validation is empty, and the manifest doesn't say why")
	}
	return m, nil
}

func parseRow(line []byte) (*Trajectory, error) {
	t := &Trajectory{}
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(t); err != nil {
		return nil, err
	}
	if err := t.Validate(); err != nil {
		return nil, err
	}
	if (Redactor{}).SecretSurvives(t) {
		return nil, errors.New("it holds what looks like a secret")
	}
	return t, nil
}
