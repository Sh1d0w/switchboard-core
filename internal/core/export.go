package core

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// An export: every chat's full record as JSON Lines in a zip, for looking into what a model
// did (local models above all). Each chat is chats/<project>/<date>-<title>-<id>/events.jsonl,
// and manifest.json lists them. Each line is one JSON object whose "record" says what it is:
//
//   - "chat" (the first line): the chat's metadata (ExportEntry, without the path);
//   - "event": one stored event as the store holds it: id, ts, type and payload (the same as
//     GET /threads/{id}/events), every type, in id order;
//   - "usage": one model request as the gateway metered it: id (the usage row), ts, model_id
//     and the tokens and cost, merged in by time (after the events of the same millisecond);
//   - "net": one stretch of connections to a host (store.NetLine), after all of those.
//
// The events are written as the store has them: secrets were masked when they were recorded,
// and nothing else is changed.

// ExportFormat is the manifest's format: 2 is events.jsonl (1 was transcript.md).
const ExportFormat = 2

// ExportManifest is the zip's manifest.json.
type ExportManifest struct {
	Format   int                `json:"format"`
	Server   string             `json:"server"`
	Created  int64              `json:"created"`
	Filter   store.ExportFilter `json:"filter"`
	Chats    []ExportEntry      `json:"chats"`
	Training *TrainingInfo      `json:"training,omitempty"`
	Redacted string             `json:"redacted"`
}

// TrainingInfo names the training dataset's files in the zip (training.go).
type TrainingInfo struct {
	Train string `json:"train"`
	Eval  string `json:"eval"`
	Stats string `json:"stats"`
}

// ExportEntry is one chat in the manifest: what says what it was, not where it ran.
type ExportEntry struct {
	ID         string   `json:"id"`
	ProjectID  string   `json:"project_id"`
	Project    string   `json:"project"`
	ParentID   string   `json:"parent_id,omitempty"`
	Kind       string   `json:"kind"`
	Role       string   `json:"role,omitempty"`
	Title      string   `json:"title"`
	ModelID    string   `json:"model_id"`
	Models     []string `json:"models"`
	Effort     string   `json:"effort,omitempty"`
	Status     string   `json:"status"`
	Archived   bool     `json:"archived"`
	Created    int64    `json:"created"`
	LastActive int64    `json:"last_active"`
	Events     int      `json:"events"`
	Requests   int      `json:"requests"`
	Path       string   `json:"path,omitempty"`
}

// exportEvent and exportUsage are events.jsonl's "event" and "usage" lines. A payload that
// isn't valid JSON (it shouldn't happen) is written as a string, in payload_raw.
type exportEvent struct {
	Record     string          `json:"record"`
	ID         int64           `json:"id"`
	TS         int64           `json:"ts"`
	Type       string          `json:"type"`
	Payload    json.RawMessage `json:"payload,omitempty"`
	PayloadRaw *string         `json:"payload_raw,omitempty"`
}

type exportUsage struct {
	Record string `json:"record"`
	store.ExportUsage
}

type exportNet struct {
	Record string `json:"record"`
	store.NetLine
}

type exportChat struct {
	Record string `json:"record"`
	ExportEntry
}

const exportPageSize = 5000

// Export writes the chats the filter picks as a zip to w. Nothing is buffered beyond one
// chat's page of events (the training dataset reads each chat a second time and holds one
// chat's events at a time, plus its surviving examples); an error after the first byte
// leaves the zip unfinished.
func (e *Engine) Export(w io.Writer, f store.ExportFilter, opts TrainingOptions) error {
	chats, err := e.st.ExportChats(f)
	if err != nil {
		return err
	}
	names := map[string]string{}
	if ps, err := e.st.Projects(); err == nil {
		for _, p := range ps {
			names[p.ID] = p.Name
		}
	}
	zw := zip.NewWriter(w)
	m := ExportManifest{Format: ExportFormat, Server: Build, Created: time.Now().UnixMilli(), Filter: f, Chats: []ExportEntry{},
		Redacted: "Secret values of each project were masked (•••) when the events were recorded; nothing else is removed from the events.jsonl files. The training dataset, when present, is redacted further (secrets, home paths and internal ids in the text)."}
	entries := []ExportEntry{}
	for _, c := range chats {
		project := names[c.ProjectID]
		if project == "" {
			project = c.ProjectID
		}
		// (titles are written by models, from what they saw: masked like the events were)
		c.Title, c.Role = e.maskText(c.ProjectID, c.Title), e.maskText(c.ProjectID, c.Role)
		project = e.maskText(c.ProjectID, project)
		dir := "chats/" + fileSlug(project, 40) + "/" + time.UnixMilli(c.Created).UTC().Format("2006-01-02") + "-" + fileSlug(c.Title, 50) + "-" + c.ID
		entry := ExportEntry{ID: c.ID, ProjectID: c.ProjectID, Project: project, ParentID: c.ParentID, Kind: c.Kind,
			Role: c.Role, Title: c.Title, ModelID: c.ModelID, Models: c.Models, Effort: c.Effort, Status: c.Status,
			Archived: c.Archived, Created: c.Created, LastActive: c.LastActive, Events: c.Events, Requests: c.Requests}
		fw, err := zw.CreateHeader(&zip.FileHeader{Name: dir + "/events.jsonl", Method: zip.Deflate, Modified: time.UnixMilli(c.LastActive)})
		if err != nil {
			return err
		}
		if err := e.writeEvents(fw, entry); err != nil {
			return err
		}
		entry.Path = dir + "/events.jsonl"
		m.Chats = append(m.Chats, entry)
		entries = append(entries, entry)
	}
	if opts.Enabled {
		if err := e.writeTraining(zw, entries, opts, &m); err != nil {
			return err
		}
	}
	fw, err := zw.Create("manifest.json")
	if err != nil {
		return err
	}
	enc := json.NewEncoder(fw)
	enc.SetIndent("", "  ")
	if err := enc.Encode(m); err != nil {
		return err
	}
	return zw.Close()
}

// writeEvents writes a chat's events.jsonl: its metadata, then its events and model requests
// in time order, one page of each at a time.
func (e *Engine) writeEvents(w io.Writer, c ExportEntry) error {
	var b bytes.Buffer
	enc := json.NewEncoder(&b) // (one line per Encode)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(exportChat{Record: "chat", ExportEntry: c}); err != nil {
		return err
	}
	var usage []store.ExportUsage
	var usageAfter int64
	usageDone := false
	// nextUsage is the chat's next model request, paging them in as needed (nil after the last).
	nextUsage := func() (*store.ExportUsage, error) {
		if len(usage) == 0 && !usageDone {
			var err error
			if usage, err = e.st.ThreadUsageAfter(c.ID, usageAfter, exportPageSize); err != nil {
				return nil, err
			}
			usageDone = len(usage) < exportPageSize
			if len(usage) > 0 {
				usageAfter = usage[len(usage)-1].ID
			}
		}
		if len(usage) == 0 {
			return nil, nil
		}
		return &usage[0], nil
	}
	// flushUsage writes the requests made before ts (all of them when ts is -1).
	flushUsage := func(ts int64) error {
		for {
			u, err := nextUsage()
			if err != nil || u == nil || (ts >= 0 && u.TS >= ts) {
				return err
			}
			if err := enc.Encode(exportUsage{Record: "usage", ExportUsage: *u}); err != nil {
				return err
			}
			usage = usage[1:]
		}
	}
	var since int64
	for {
		evs, err := e.st.Events("", c.ID, since, exportPageSize)
		if err != nil {
			return err
		}
		for _, ev := range evs {
			if err := flushUsage(ev.TS); err != nil {
				return err
			}
			line := exportEvent{Record: "event", ID: ev.ID, TS: ev.TS, Type: ev.Type, Payload: ev.Payload}
			if !json.Valid(ev.Payload) {
				raw := string(ev.Payload)
				line.Payload, line.PayloadRaw = nil, &raw
			}
			if err := enc.Encode(line); err != nil {
				return err
			}
			since = ev.ID
		}
		if len(evs) < exportPageSize {
			if err := flushUsage(-1); err != nil {
				return err
			}
			e.flushNetChat(c.ID)
			lines, err := e.st.NetLog(c.ID)
			if err != nil {
				return err
			}
			for i := len(lines) - 1; i >= 0; i-- {
				if err := enc.Encode(exportNet{Record: "net", NetLine: lines[i]}); err != nil {
					return err
				}
			}
		}
		if _, err := w.Write(b.Bytes()); err != nil {
			return err
		}
		b.Reset()
		if len(evs) < exportPageSize {
			return nil
		}
	}
}

// writeTraining builds the training dataset from the exported chats' stored
// events (a second read per chat, holding one chat's events at a time) and
// writes training/train.jsonl, training/eval.jsonl and training/stats.json
// into the zip. Candidates from every chat are filtered together, so dedup is
// dataset-wide.
func (e *Engine) writeTraining(zw *zip.Writer, entries []ExportEntry, opts TrainingOptions, m *ExportManifest) error {
	st := newStats(opts)
	dropped := map[string]int{}
	flt := newExampleFilter(opts, dropped)
	for _, entry := range entries {
		st.Conversations++
		var evs []store.Event
		var since int64
		for {
			page, err := e.st.Events("", entry.ID, since, exportPageSize)
			if err != nil {
				return err
			}
			evs = append(evs, page...)
			if len(page) < exportPageSize {
				break
			}
			since = page[len(page)-1].ID
		}
		chatCands, chatDropped := trainingCandidates(evs, entry, opts, st)
		for k, v := range chatDropped {
			dropped[k] += v
		}
		for _, ex := range chatCands {
			flt.add(ex)
		}
	}
	kept := flt.kept
	train, eval := splitExamples(kept, opts)
	st.finish(dropped, kept, train, eval)
	write := func(name string, xs []trainingExample) error {
		fw, err := zw.Create(name)
		if err != nil {
			return err
		}
		for _, ex := range xs {
			b, err := marshalExample(ex)
			if err != nil {
				return err
			}
			if _, err := fw.Write(b); err != nil {
				return err
			}
		}
		return nil
	}
	if err := write("training/train.jsonl", train); err != nil {
		return err
	}
	if err := write("training/eval.jsonl", eval); err != nil {
		return err
	}
	fw, err := zw.Create("training/stats.json")
	if err != nil {
		return err
	}
	enc := json.NewEncoder(fw)
	enc.SetIndent("", "  ")
	if err := enc.Encode(st); err != nil {
		return err
	}
	m.Training = &TrainingInfo{Train: "training/train.jsonl", Eval: "training/eval.jsonl", Stats: "training/stats.json"}
	return nil
}

var slugBad = lazyRegexp(`[^a-z0-9]+`)

// fileSlug is a file name part made of ASCII letters, digits and dashes, at most n long.
func fileSlug(s string, n int) string {
	s = strings.Trim(slugBad.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if len(s) > n {
		s = strings.TrimRight(s[:n], "-")
	}
	if s == "" {
		s = "untitled"
	}
	return s
}
