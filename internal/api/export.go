package api

import (
	"fmt"
	"log"
	"math"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// exportFilter reads ?from=&to= (unix ms, both needed) and the repeatable ?project= and
// ?model= of the export routes.
func exportFilter(r *http.Request) (store.ExportFilter, error) {
	q := r.URL.Query()
	from, err1 := strconv.ParseInt(q.Get("from"), 10, 64)
	to, err2 := strconv.ParseInt(q.Get("to"), 10, 64)
	if err1 != nil || err2 != nil || from < 0 || to <= 0 {
		return store.ExportFilter{}, fmt.Errorf("from and to: unix milliseconds")
	}
	if from > to {
		return store.ExportFilter{}, fmt.Errorf("from is after to")
	}
	return store.ExportFilter{From: from, To: to, Projects: nonEmpty(q["project"]), Models: nonEmpty(q["model"])}, nil
}

func nonEmpty(xs []string) []string {
	return slices.DeleteFunc(slices.Clone(xs), func(s string) bool { return s == "" })
}

// trainingOptions reads the export's training-dataset parameters, mirroring
// --no-training-dataset, --eval-frac, --seed, --include-internal,
// --include-models/--exclude-models and --min/max-length (there is no CLI for
// this export: it is a download, so the options are query parameters).
// Defaults: dataset on, eval 0.1, seed 42, internal off, prompt 20-4000 and
// response 20-8000 estimated tokens. min_length/max_length set both bounds
// when the specific ones are absent.
func trainingOptions(r *http.Request) (core.TrainingOptions, error) {
	q := r.URL.Query()
	opts := core.DefaultTrainingOptions()
	boolParam := func(name string, def bool) (bool, error) {
		v := q.Get(name)
		if v == "" {
			return def, nil
		}
		switch v {
		case "1", "true":
			return true, nil
		case "0", "false":
			return false, nil
		}
		return false, fmt.Errorf("%s: want 1 or 0", name)
	}
	if v, err := boolParam("no_training_dataset", false); err != nil {
		return opts, err
	} else if v {
		opts.Enabled = false
	}
	// default to the current state, so no_training_dataset is not overwritten
	if v, err := boolParam("training_dataset", opts.Enabled); err != nil {
		return opts, err
	} else {
		opts.Enabled = v
	}
	if v := q.Get("eval_frac"); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f >= 1 {
			return opts, fmt.Errorf("eval_frac: want a number in [0, 1)")
		}
		opts.EvalFrac = f
	}
	if v := q.Get("seed"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return opts, fmt.Errorf("seed: want an integer")
		}
		opts.Seed = n
	}
	if v, err := boolParam("include_internal", false); err != nil {
		return opts, err
	} else {
		opts.IncludeInternal = v
	}
	if _, ok := q["include_models"]; ok {
		if ms := nonEmpty(q["include_models"]); len(ms) > 0 {
			opts.IncludeModels = ms
		}
	}
	if _, ok := q["exclude_models"]; ok {
		if ms := nonEmpty(q["exclude_models"]); len(ms) > 0 {
			opts.ExcludeModels = ms
		}
	}
	intParam := func(name string) (int, bool, error) {
		if v := q.Get(name); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return 0, true, fmt.Errorf("%s: want a non-negative integer", name)
			}
			return n, true, nil
		}
		return 0, false, nil
	}
	if n, ok, err := intParam("min_length"); err != nil {
		return opts, err
	} else if ok {
		opts.MinPromptTokens, opts.MinRespTokens = n, n
	}
	if n, ok, err := intParam("max_length"); err != nil {
		return opts, err
	} else if ok {
		opts.MaxPromptTokens, opts.MaxRespTokens = n, n
	}
	for _, p := range []struct {
		name string
		dst  *int
	}{
		{"min_prompt_tokens", &opts.MinPromptTokens},
		{"max_prompt_tokens", &opts.MaxPromptTokens},
		{"min_response_tokens", &opts.MinRespTokens},
		{"max_response_tokens", &opts.MaxRespTokens},
	} {
		if n, ok, err := intParam(p.name); err != nil {
			return opts, err
		} else if ok {
			*p.dst = n
		}
	}
	if opts.MinPromptTokens > opts.MaxPromptTokens || opts.MinRespTokens > opts.MaxRespTokens {
		return opts, fmt.Errorf("min length is after max length")
	}
	return opts, nil
}

type exportCount struct {
	ID    string `json:"id"`
	Chats int    `json:"chats"`
}

func (a *API) exportRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	// What an export with these filters holds ({chats, events, requests}), and the projects and models
	// active in the range whatever the filters (with their chat counts), to pick from.
	h("GET /api/v1/export/preview", func(w http.ResponseWriter, r *http.Request) error {
		f, err := exportFilter(r)
		if err != nil {
			return err
		}
		all, err := a.st.ExportChats(store.ExportFilter{From: f.From, To: f.To})
		if err != nil {
			return err
		}
		var chats, events, requests int
		projects, models := []exportCount{}, []exportCount{}
		bump := func(list *[]exportCount, id string) {
			for i := range *list {
				if (*list)[i].ID == id {
					(*list)[i].Chats++
					return
				}
			}
			*list = append(*list, exportCount{ID: id, Chats: 1})
		}
		for _, c := range all {
			bump(&projects, c.ProjectID)
			for _, m := range c.Models {
				bump(&models, m)
			}
		}
		picked := all
		if len(f.Projects) > 0 || len(f.Models) > 0 { // (the export's own query: the counts can't drift from it)
			if picked, err = a.st.ExportChats(f); err != nil {
				return err
			}
		}
		for _, c := range picked {
			chats++
			events += c.Events
			requests += c.Requests
		}
		writeJSON(w, 200, map[string]any{"chats": chats, "events": events, "requests": requests, "projects": projects, "models": models})
		return nil
	})
	// The chats as a zip of events.jsonl files (core/export.go) and a manifest, streamed as it's made.
	h("GET /api/v1/export", func(w http.ResponseWriter, r *http.Request) error {
		f, err := exportFilter(r)
		if err != nil {
			return err
		}
		opts, err := trainingOptions(r)
		if err != nil {
			return err
		}
		name := fmt.Sprintf("switchboard-export-%s-%s.zip", time.UnixMilli(f.From).UTC().Format("20060102"), time.UnixMilli(f.To).UTC().Format("20060102"))
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
		w.Header().Set("Cache-Control", "no-store")
		_ = http.NewResponseController(w).SetWriteDeadline(time.Time{}) // (a big export takes a while)
		w.WriteHeader(200)
		if err := a.e.Export(w, f, opts); err != nil {
			// Past the header the status can't change: the connection is cut instead, so the
			// client sees a failed download, not a short zip it would keep.
			log.Printf("export: %v", err)
			panic(http.ErrAbortHandler)
		}
		return nil
	})
}
