package api

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// skillRoutes: a project's skills, its own and the system ones (marked by source).
//
//	GET    /api/v1/projects/{id}/skills          list, without instructions
//	GET    /api/v1/projects/{id}/skills/{name}   one with its instructions (?source=system|project)
//	PUT    /api/v1/projects/{id}/skills/{name}   {description, arguments, body, base_version?} or {content}: create or replace the project's
//	DELETE /api/v1/projects/{id}/skills/{name}   the project's (a system skill it replaced comes back)
//	GET|PUT|DELETE /api/v1/projects/{id}/skills/{name}/files/{path}   one of its files
//	POST /api/v1/projects/{id}/skill-imports {url}; GET, DELETE …/{iid}; POST …/{iid}/install
func (a *API) skillRoutes(h func(pattern string, fn func(w http.ResponseWriter, r *http.Request) error)) {
	h("GET /api/v1/projects/{id}/skills", func(w http.ResponseWriter, r *http.Request) error {
		if _, err := a.st.Project(r.PathValue("id")); err != nil {
			return err
		}
		xs, err := a.e.Skills(r.PathValue("id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, nonNil(xs))
		return nil
	})
	h("GET /api/v1/projects/{id}/skills/{name}", func(w http.ResponseWriter, r *http.Request) error {
		if _, err := a.st.Project(r.PathValue("id")); err != nil {
			return err
		}
		s, err := a.e.Skill(r.PathValue("id"), r.PathValue("name"), r.URL.Query().Get("source"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, s)
		return nil
	})
	h("PUT /api/v1/projects/{id}/skills/{name}", func(w http.ResponseWriter, r *http.Request) error {
		if _, err := a.st.Project(r.PathValue("id")); err != nil {
			return err
		}
		var req struct {
			Description string `json:"description"`
			Arguments   string `json:"arguments"`
			Body        string `json:"body"`
			Content     string `json:"content"` // or the whole file: frontmatter and instructions
			// the version the editor started from ("" for a new skill): a save over a change made
			// meanwhile is refused (409); absent, the save replaces whatever is there
			BaseVersion *string `json:"base_version"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		sk := core.Skill{Name: r.PathValue("name"), Description: req.Description, Arguments: req.Arguments, Body: req.Body}
		if req.Content != "" {
			parsed, err := core.SkillFromFile(req.Content)
			if err != nil {
				return err
			}
			if parsed.Name != sk.Name {
				return fmt.Errorf("the file names the skill %q, not %q", parsed.Name, sk.Name)
			}
			sk = *parsed
		}
		created, err := a.e.SaveSkillAt(r.PathValue("id"), "", sk, "", req.BaseVersion)
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"ok": true, "created": created})
		return nil
	})
	h("DELETE /api/v1/projects/{id}/skills/{name}", func(w http.ResponseWriter, r *http.Request) error {
		if _, err := a.st.Project(r.PathValue("id")); err != nil {
			return err
		}
		return ok(w, a.e.DeleteSkill(r.PathValue("id"), r.PathValue("name")))
	})
	// a skill's files (besides SKILL.md): read one; add or replace one (the body as it is,
	// ?exec=1 for a script); remove one
	h("GET /api/v1/projects/{id}/skills/{name}/files/{path...}", func(w http.ResponseWriter, r *http.Request) error {
		if _, err := a.st.Project(r.PathValue("id")); err != nil {
			return err
		}
		b, f, err := a.e.SkillFileContent(r.PathValue("id"), r.PathValue("name"), r.PathValue("path"))
		if err != nil {
			return err
		}
		writeSkillFile(w, b, f.Text, f.Exec)
		return nil
	})
	h("PUT /api/v1/projects/{id}/skills/{name}/files/{path...}", func(w http.ResponseWriter, r *http.Request) error {
		if _, err := a.st.Project(r.PathValue("id")); err != nil {
			return err
		}
		b, err := io.ReadAll(io.LimitReader(r.Body, 4<<20+1))
		if err != nil {
			return err
		}
		if len(b) > 4<<20 {
			return fmt.Errorf("a skill file is at most 4 MB")
		}
		if b == nil {
			b = []byte{}
		}
		return ok(w, a.e.SaveSkillFile(r.PathValue("id"), r.PathValue("name"), r.PathValue("path"), b, r.URL.Query().Get("exec") == "1"))
	})
	h("DELETE /api/v1/projects/{id}/skills/{name}/files/{path...}", func(w http.ResponseWriter, r *http.Request) error {
		if _, err := a.st.Project(r.PathValue("id")); err != nil {
			return err
		}
		return ok(w, a.e.SaveSkillFile(r.PathValue("id"), r.PathValue("name"), r.PathValue("path"), nil, false))
	})

	// importing from GitHub: fetch the skill's folder (only it, at one commit) to look at, then
	// install it or let it go
	h("POST /api/v1/projects/{id}/skill-imports", func(w http.ResponseWriter, r *http.Request) error {
		if _, err := a.st.Project(r.PathValue("id")); err != nil {
			return err
		}
		var req struct {
			URL string `json:"url"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		imp, err := a.e.StageSkillImport(r.Context(), r.PathValue("id"), req.URL)
		if err != nil {
			return err
		}
		writeJSON(w, 200, imp)
		return nil
	})
	h("GET /api/v1/projects/{id}/skill-imports/{iid}", func(w http.ResponseWriter, r *http.Request) error {
		if _, err := a.st.Project(r.PathValue("id")); err != nil {
			return err
		}
		imp, err := a.e.SkillImportOf(r.PathValue("id"), r.PathValue("iid"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, imp)
		return nil
	})
	h("GET /api/v1/projects/{id}/skill-imports/{iid}/files/{path...}", func(w http.ResponseWriter, r *http.Request) error {
		if _, err := a.st.Project(r.PathValue("id")); err != nil {
			return err
		}
		b, err := a.e.SkillImportFile(r.PathValue("id"), r.PathValue("iid"), r.PathValue("path"))
		if err != nil {
			return err
		}
		writeSkillFile(w, b, utf8.Valid(b) && !bytes.Contains(b, []byte{0}), false)
		return nil
	})
	h("POST /api/v1/projects/{id}/skill-imports/{iid}/install", func(w http.ResponseWriter, r *http.Request) error {
		if _, err := a.st.Project(r.PathValue("id")); err != nil {
			return err
		}
		imp, err := a.e.InstallSkillImport(r.PathValue("id"), r.PathValue("iid"), "", false)
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"ok": true, "name": imp.Name})
		return nil
	})
	h("DELETE /api/v1/projects/{id}/skill-imports/{iid}", func(w http.ResponseWriter, r *http.Request) error {
		if _, err := a.st.Project(r.PathValue("id")); err != nil {
			return err
		}
		return ok(w, a.e.DropSkillImport(r.PathValue("id"), r.PathValue("iid")))
	})
}

// writeSkillFile sends a skill file as it is: text as text, anything else as data (never a
// page a browser would run).
func writeSkillFile(w http.ResponseWriter, b []byte, text, exec bool) {
	if text {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", "attachment")
	if exec {
		w.Header().Set("X-Skill-File-Exec", "1")
	}
	_, _ = w.Write(b)
}
