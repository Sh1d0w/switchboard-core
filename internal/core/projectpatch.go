package core

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/chatdev"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// ProjectPatch is a project's settings, each only when it's set: the body of POST /projects (a
// new project) and PATCH /projects/{id} (a change). The API and Operator make and change projects
// through CreateProject and PatchProject, so both are checked the same way.
type ProjectPatch struct {
	Name         *string            `json:"name"`
	Repos        *[]store.Repo      `json:"repos"`
	Bootstrap    *string            `json:"bootstrap"`
	StartHook    *string            `json:"start_hook"`
	Env          *map[string]string `json:"env"`
	DefaultModel *string            `json:"default_model"`
	Network      *string            `json:"network"`
	Allow        *[]string          `json:"allow"`
	Permission   *string            `json:"permission"`
	// chats run only on machines with all of these labels
	MachineLabels *[]string `json:"machine_labels"`
	FallbackModel *string   `json:"fallback_model"`
	// its stage agents, by slot (store.StageNames): one left out stays, null is none
	Stages map[string]*StagePatch `json:"stages"`
	// the advisor slot's model alone, for apps before level 3 ("" or "off": none); Stages wins
	Advisor *string `json:"advisor"`
	// its chats' reasoning effort when they set none (for models that take it); "" the model's
	DefaultEffort *string `json:"default_effort"`
	// the model agents start on when none is named; "" the model of the chat that starts them
	DefaultAgentModel *string `json:"default_agent_model"`
	// that model's reasoning effort, a level it takes; "" none. A new agent model without one
	// keeps the effort it had when it takes it, else drops it (apps before level 4)
	DefaultAgentEffort *string `json:"default_agent_effort"`
	// Docker for agents: "on" or "off" (set explicitly), "" (back to the default, on)
	Docker *string `json:"docker"`
	// Android devices for agents: "on" or "off" (the default); the API level (0: the
	// default) and the shape ("": the default)
	Android        *string `json:"android"`
	AndroidAPI     *int    `json:"android_api"`
	AndroidProfile *string `json:"android_profile"`
	// Agents' browser: "on" or "off", or "" (back to the server's default); its shape ("":
	// desktop) and software WebGL (browser.go)
	Browser      *string `json:"browser"`
	BrowserShape *string `json:"browser_shape"`
	BrowserWebGL *bool   `json:"browser_webgl"`
}

// NeedsConfirm: the patch changes something a second Owner device (or the bootstrap secret)
// confirms: any field but the models, efforts and stage agents. PATCH /projects/{id} and
// Operator's cards both ask it.
func (req ProjectPatch) NeedsConfirm() bool {
	req.DefaultModel, req.FallbackModel, req.DefaultEffort = nil, nil, nil
	req.DefaultAgentModel, req.DefaultAgentEffort = nil, nil
	req.Stages, req.Advisor = nil, nil
	return !reflect.ValueOf(req).IsZero()
}

// StagePatch is a stage slot as it will be, whole: its model ("" none; required, so that an
// effort on its own never clears one) and effort ("" the default).
type StagePatch struct {
	Model  *string `json:"model"`
	Effort string  `json:"effort"`
}

// apply checks the patch's fields and sets them on p.
func (req ProjectPatch) apply(p *store.Project, st *store.Store) error {
	if req.Name != nil {
		p.Name = strings.TrimSpace(*req.Name)
	}
	if req.Repos != nil {
		CleanRepos(*req.Repos)
		if err := ValidateRepos(*req.Repos); err != nil {
			return err
		}
		p.Repos = *req.Repos
	}
	if req.Bootstrap != nil {
		p.Bootstrap = *req.Bootstrap
	}
	if req.StartHook != nil {
		p.StartHook = *req.StartHook
	}
	if req.Env != nil {
		for k := range *req.Env {
			if !EnvNameOK(k) {
				return fmt.Errorf("invalid variable name %q", k)
			}
		}
		p.Env = *req.Env
	}
	if req.DefaultModel != nil {
		if *req.DefaultModel != "" {
			if _, err := st.Model(*req.DefaultModel); err != nil {
				return fmt.Errorf("unknown model %q", *req.DefaultModel)
			}
		}
		p.DefaultModel = *req.DefaultModel
	}
	if req.Network != nil {
		switch *req.Network {
		case "open", "restricted", "none":
			p.Network = *req.Network
		default:
			return fmt.Errorf("network must be open, restricted or none")
		}
	}
	if req.Permission != nil {
		if *req.Permission != "auto" && *req.Permission != "ask" {
			return fmt.Errorf("permission must be auto or ask")
		}
		p.Permission = *req.Permission
	}
	if req.Allow != nil {
		p.Allow = *req.Allow
	}
	if req.MachineLabels != nil {
		p.MachineLabels = CleanLabels(*req.MachineLabels)
	}
	if req.FallbackModel != nil {
		if *req.FallbackModel != "" {
			if _, err := st.Model(*req.FallbackModel); err != nil {
				return fmt.Errorf("unknown fallback model %q", *req.FallbackModel)
			}
		}
		p.FallbackModel = *req.FallbackModel
	}
	if req.Android != nil {
		switch v := strings.TrimSpace(*req.Android); v {
		case "on":
			p.Android = "on"
		case "off", "":
			p.Android = ""
		default:
			return fmt.Errorf("android: on or off, not %q", v)
		}
	}
	if req.AndroidAPI != nil {
		if _, ok := chatdev.Pins().Image(*req.AndroidAPI); !ok && *req.AndroidAPI != 0 {
			return fmt.Errorf("android_api: %d isn't offered (offered: %v)", *req.AndroidAPI, chatdev.Pins().APIs())
		}
		p.AndroidAPI = *req.AndroidAPI
	}
	if req.AndroidProfile != nil {
		if _, ok := chatdev.ProfileByID(*req.AndroidProfile); !ok && *req.AndroidProfile != "" {
			return fmt.Errorf("android_profile: phone, phone_hd or tablet, not %q", *req.AndroidProfile)
		}
		p.AndroidProfile = *req.AndroidProfile
	}
	if req.Browser != nil {
		switch v := strings.TrimSpace(*req.Browser); v {
		case "on", "off", "":
			p.Browser = v
		default:
			return fmt.Errorf("browser: on, off or \"\" (the default), not %q", v)
		}
	}
	if req.BrowserShape != nil {
		v := strings.TrimSpace(*req.BrowserShape)
		if _, ok := browserShape(v); !ok {
			return fmt.Errorf("browser_shape: %s, not %q", shapeIDs(), v)
		}
		if v == BrowserShapes[0].ID {
			v = "" // (the default, as it reads)
		}
		p.BrowserShape = v
	}
	if req.BrowserWebGL != nil {
		p.BrowserWebGL = *req.BrowserWebGL
	}
	if req.Docker != nil {
		switch v := strings.TrimSpace(*req.Docker); v {
		case "": // (back to the default)
			p.Docker = ""
		case "on", "off": // (set: it reads back with docker_default false)
			p.Docker = v
		default:
			return fmt.Errorf("docker: on or off, not %q", v)
		}
	}
	if req.DefaultAgentModel != nil {
		v := strings.TrimSpace(*req.DefaultAgentModel)
		if v != "" {
			m, err := st.Model(v)
			if err != nil {
				return fmt.Errorf("unknown agent model %q", v)
			}
			if !CanRunAgents(*m) {
				return fmt.Errorf("%s can't run agents (it doesn't use tools, or is an embedding model)", m.Name)
			}
		}
		p.DefaultAgentModel = v
		if req.DefaultAgentEffort == nil && p.DefaultAgentEffort != "" {
			if m, err := st.Model(v); err != nil || !m.Caps.HasEffort(p.DefaultAgentEffort) {
				p.DefaultAgentEffort = ""
			}
		}
	}
	if req.DefaultAgentEffort != nil {
		v := strings.TrimSpace(*req.DefaultAgentEffort)
		if v != "" {
			if p.DefaultAgentModel == "" {
				return errors.New("agent model: an effort needs a model")
			}
			m, err := st.Model(p.DefaultAgentModel)
			if err != nil {
				return fmt.Errorf("unknown agent model %q", p.DefaultAgentModel)
			}
			if err := effortOK(m, v); err != nil {
				return fmt.Errorf("agent model: %w", err)
			}
		}
		p.DefaultAgentEffort = v
	}
	if _, given := req.Stages["advisor"]; req.Advisor != nil && !given {
		v := strings.TrimSpace(*req.Advisor)
		if v == "off" {
			v = ""
		} else if v == "default" { // (what swbctl took for the server's)
			return errors.New("there is no server-wide advisor any more: name a model, or off for none")
		}
		slot := StagePatch{Model: &v}
		if m, err := st.Model(v); err == nil && m.Caps.HasEffort(p.Stages.Advisor.Effort) {
			slot.Effort = p.Stages.Advisor.Effort
		}
		if err := slot.apply(p, st, "advisor"); err != nil {
			return err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(req.Stages)) {
		if err := req.Stages[name].apply(p, st, name); err != nil {
			return err
		}
	}
	if req.DefaultEffort != nil {
		if err := ValidEffortLevel(*req.DefaultEffort); err != nil {
			return err
		}
		p.DefaultEffort = *req.DefaultEffort
	}
	if p.Name == "" {
		return fmt.Errorf("name is required")
	}
	return nil
}

// apply checks a stage slot and sets it on p (nil: none).
func (sp *StagePatch) apply(p *store.Project, st *store.Store, name string) error {
	slot := p.Stages.Slot(name)
	if slot == nil {
		return fmt.Errorf("unknown stage %q (%s)", name, strings.Join(store.StageNames, ", "))
	}
	if sp == nil {
		*slot = store.StageAgent{}
		return nil
	}
	if sp.Model == nil {
		return fmt.Errorf("%s: model is required (\"\" for none)", name)
	}
	v := store.StageAgent{Model: strings.TrimSpace(*sp.Model), Effort: strings.TrimSpace(sp.Effort)}
	if v.Model == "" {
		if v.Effort != "" {
			return fmt.Errorf("%s: an effort needs a model", name)
		}
		*slot = v
		return nil
	}
	m, err := st.Model(v.Model)
	if err != nil {
		return fmt.Errorf("unknown %s model %q", name, v.Model)
	}
	if name == "advisor" { // (it may answer without tools)
		err = CheckAdvisor(st, v.Model)
	} else if !CanRunAgents(*m) {
		err = fmt.Errorf("%s can't run agents (it doesn't use tools, or is an embedding model)", m.Name)
	}
	if err == nil && v.Effort != "" {
		err = effortOK(m, v.Effort)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	*slot = v
	return nil
}

// EnvNameOK: k may name an environment variable (a project's variable or secret).
func EnvNameOK(k string) bool {
	if k == "" {
		return false
	}
	for i, c := range k {
		if !(c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (i > 0 && c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

// CreateProject checks a new project's settings and makes it, with its main chat when it has a
// model to run it (the first one that may use tools, when it names none).
func (e *Engine) CreateProject(ctx context.Context, req ProjectPatch) (*store.Project, error) {
	p := &store.Project{Network: "open"}
	if err := req.apply(p, e.st); err != nil {
		return nil, err
	}
	if err := e.ValidateRepoConns(p.Repos); err != nil {
		return nil, err
	}
	if err := e.CheckNewRepos(ctx, p.Repos, nil); err != nil {
		return nil, err
	}
	if p.DefaultModel == "" { // pick the first tool-capable model
		ms, _ := e.st.Models()
		for _, m := range ms {
			if m.Caps.Tools == nil || *m.Caps.Tools {
				p.DefaultModel = m.ID
				break
			}
		}
	}
	if err := e.st.CreateProject(p); err != nil {
		return nil, err
	}
	e.Emit(p.ID, "", "project", p, false)
	if p.DefaultModel != "" {
		_, _ = e.MainThread(p.ID) // every project has one main chat
	}
	return p, nil
}

// projectChange is a checked ProjectPatch: the project as it will be, and what it was.
type projectChange struct {
	p                                                    *store.Project
	before                                               []store.Repo
	permission, agentModel, agentEffort, docker, android string
	stages                                               store.Stages
	browser                                              bool // (its browser was on: browserOn)
}

// checkProjectPatch checks all of a patch against the project as it is now, saving nothing:
// new repositories are looked up (their connections, the repository policy, their branches).
func (e *Engine) checkProjectPatch(ctx context.Context, id string, req ProjectPatch) (*projectChange, error) {
	p, err := e.st.Project(id)
	if err != nil {
		return nil, err
	}
	c := &projectChange{p: p, before: p.Repos,
		permission: p.Permission, stages: p.Stages, agentModel: p.DefaultAgentModel, agentEffort: p.DefaultAgentEffort, docker: p.Docker, android: p.Android, browser: browserOn(p)}
	if err := req.apply(p, e.st); err != nil {
		return nil, err
	}
	if err := e.ValidateRepoConns(p.Repos); err != nil {
		return nil, err
	}
	if err := e.CheckNewRepos(ctx, p.Repos, c.before); err != nil {
		return nil, err
	}
	if err := e.CheckRepoBranches(ctx, p, c.before); err != nil {
		return nil, err
	}
	return c, nil
}

// CheckProjectPatch says whether PatchProject would take the patch, without saving anything.
func (e *Engine) CheckProjectPatch(ctx context.Context, id string, req ProjectPatch) error {
	_, err := e.checkProjectPatch(ctx, id, req)
	return err
}

// PatchProject checks a change to a project's settings and saves it, then puts it into effect:
// every app and machine hears of it, Docker and Android devices switch, running chats reload
// for a new permission mode or stage agents (after their current turn), and a changed bootstrap
// script builds the image again. It returns the project as saved.
func (e *Engine) PatchProject(ctx context.Context, id string, req ProjectPatch) (*store.Project, error) {
	// One patch at a time per project, through the save and the sweep of the removed
	// repositories: two patches interleaving could each clean the repositories the other's
	// snapshot still had (the sweep works on the list it just saved), and a patch checked
	// against a half-saved project accepts or refuses the wrong thing. The fan-out below the
	// sweep is not part of the critical section.
	l := e.lock("project:" + id)
	l.Lock()
	c, err := e.checkProjectPatch(ctx, id, req)
	if err != nil {
		l.Unlock()
		return nil, err
	}
	p := c.p
	if err := e.st.UpdateProject(p); err != nil {
		l.Unlock()
		return nil, err
	}
	// A repository that left the list has its data cleaned before the save is done, so a chat
	// started on the next request never sees it in /sb/upstream; the sweep itself is quick and
	// its slow parts (Docker's listing) are logged, retried by Reconcile.
	e.sweepRemovedRepos(ctx, p)
	l.Unlock()
	e.RepoBranchesChanged(p, c.before) // (sb/main follows a repository's new branch while it holds no accepted work)
	e.Emit(p.ID, "", "project", p, false)
	e.ProjectUpdated(p)
	if p.Docker != c.docker {
		e.DockerSwitched(p)
	}
	if p.Android != c.android {
		e.AndroidSwitched(p)
	}
	if browserOn(p) != c.browser {
		e.BrowserSwitched(p)
	}
	// running chats switch modes, or learn of their stage agents (tools and instructions), after
	// their current turn
	if p.Permission != c.permission || p.Stages != c.stages {
		e.ReloadAgents(func(t *store.Thread) bool { return t.ProjectID == p.ID })
	} else if p.DefaultAgentModel != c.agentModel || p.DefaultAgentEffort != c.agentEffort { // (those that start agents: their models list names them)
		e.ReloadAgents(func(t *store.Thread) bool { return t.ProjectID == p.ID && e.CanSpawn(t) })
	}
	if req.Bootstrap != nil && !e.ImageUpToDate(p.ID) {
		// built on a machine in the background (no script: the base image, recorded here;
		// workerbuilds.go); running chats keep their container until they're next given work
		// while idle
		e.BuildProjectImage(p.ID, "")
	}
	return p, nil
}
