// Package core is the Switchboard engine: it owns projects, threads, containers,
// the per-thread unix sockets (LLM gateway + runner control), agent messaging,
// memory and artifacts. In local mode the control plane and the machine daemon
// are the same process; the boundary between them is the runner control socket.
package core

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/Sh1d0w/switchboard-core/internal/chatdev"
	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
	"github.com/Sh1d0w/switchboard-core/internal/chatweb"
	"github.com/Sh1d0w/switchboard-core/internal/claudecode"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/logring"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

type Config struct {
	DataDir   string // durable state: db, memory, workspaces, blobs
	RunDir    string // tmpfs: sockets and start-only secrets (keep the path short)
	RunnerDir string // host path of the runner source, mounted read-only into containers
	ImagesDir string // host path of images/ (base Dockerfile)
	UID, GID  int    // who chats run as (ChatUser; their git and clean-up containers too)
	MaxDepth  int
	MaxActive int // per project
	// Log: the server's own log, as `swbctl serve` tees it (GET /api/v1/log); the engine sets
	// how its lines are cleaned (cleanLog). nil: a ring of the engine's own.
	Log *logring.Ring
}

type Engine struct {
	workNote  workNotifier // Work cards' live updates (work.go)
	workStage workStageCache
	archive   archiveChecks // what the archived chats hold (archived.go)
	// vms: this server's own chats' Docker VMs (resources.go; nil when it couldn't start), res
	// what each machine reported of its chats' resources, prepFails the preparations that
	// failed in a row per machine (a notice at three)
	vms         *chatvm.Manager
	dockerChats sync.Map // whether each chat's container started with Docker for agents (chatSpec)
	// devs: this server's own chats' Android devices (devices.go; nil when it couldn't
	// start); androidChats whether each chat's container started with them; screenViewers
	// who watches each device (screen.go), screens the streams waiting for a machine's upload
	devs         *chatdev.Manager
	androidChats sync.Map
	// claude: Claude Code on this server, for the chats of a Claude subscription (claudesub.go);
	// claudeFails: when each machine last started a chat without it (noteClaudeStart)
	claude      *claudecode.Installer
	claudeFails sync.Map
	// planStops: why the ChatGPT plan stopped a chat's turn (*planStop, by chat; planstop.go)
	planStops sync.Map
	// The ChatGPT plan (chatgptplan.go): the lock over its state's changes, the sign-ins under
	// way (by state), and when OpenAI's sign-in was last out of reach (under planLock)
	planStateMu sync.Mutex
	planAuths   struct {
		sync.Mutex
		m map[string]planAuth
	}
	planUnreachable time.Time
	// androidSwitching: projects whose Android switch-off is under way; androidOffDone: chats
	// whose device that switch-off (or a machine's report after it) turned off and told
	androidSwitching, androidOffDone sync.Map
	screenViewers                    sync.Map
	screens                          screenWaits
	// webs: this server's own chats' browsers (browser.go; nil when it couldn't start);
	// browserChats whether each chat's container started with one; browserSwitching and
	// browserOffDone as androidSwitching and androidOffDone; webReminded the browser start each
	// chat was last reminded of at a turn's end
	webs                                           *chatweb.Manager
	browserChats, browserSwitching, browserOffDone sync.Map
	// browserDownloadTold: the chats told they have a browser of their own, when they asked
	// for a browser's download (browserDownloadNote)
	browserDownloadTold sync.Map
	// bctl: take control of the chats' browsers, and who watches each (browsercontrol.go)
	bctl        browserCtls
	webReminded sync.Map
	res         resBook
	regLogins   registryBook // what the machines hold of the projects' registry logins (registrylogins.go)
	prepFails   sync.Map
	reconcileMu sync.Mutex // one reconcileRuns pass at a time (automations.go)
	// repoFlagged: repositories a chat's start refused for what their host resolved to
	// (project id + "\x00" + repo name → message), shown in project settings (repopolicy.go)
	repoFlagged sync.Map
	// verifyAsked: helpers whose report was refused for want of a run after their last change
	// (thread id → the event id of the change it was asked about): once per change (runledger.go)
	verifyAsked sync.Map
	// the net log's (netlog.go): connections to write
	netlog   *NetRecorder
	netFlush sync.Mutex
	// uploadRefused: GitHub repositories ("owner/repo") whose image upload was refused for
	// good, with when (prtools.go)
	uploadRefused sync.Map
	// planAnswerMu: one pick on a plan at a time (plananswer.go)
	planAnswerMu sync.Mutex
	// netBlocks: each chat's recent record of its proxy refusing a host it could ask about
	// (thread id + "\x00" + host → time.Time; netask.go)
	netBlocks sync.Map
	// todoEndAsked: chats asked to update their list at a turn's end, with the user's latest
	// message then (thread id → its event id; todoend.go)
	todoEndAsked sync.Map
	// todoTold: what a coordinator's state note showed of its list this turn (thread id →
	// []string); todoShown: the list as the apps were last told of it, with its checks (todocheck.go)
	todoTold, todoShown sync.Map
	// devTurnEnded: when each chat's last turn ended (an Android device stops sooner while its
	// chat isn't working: devicequiet.go); devReminded: the device start each chat was last
	// reminded to stop, at a turn's end
	devTurnEnded sync.Map
	devReminded  sync.Map
	// questionEndAsked: chats asked at a turn's end to close the questions the user's message
	// may have answered, or still to be asked at the next one's (thread id → questionAsk: that
	// message's event id and the note's mail; askclose.go: once per message)
	questionEndAsked sync.Map
	// questionClosed: when a chat last closed a question with close_question (thread id → ms):
	// a turn it did that in isn't asked at its end (askclose.go)
	questionClosed sync.Map
	// verifyEndAsked: chats asked at a turn's end to verify the code they changed, with the
	// user's latest message then (todoend.go: once per message)
	verifyEndAsked sync.Map
	// verifyChecked: how far (an event id) a plain chat's work was checked at its turns' ends:
	// the next check reads from there, so a change held back (a question to the user, a message
	// waiting) is still checked at the next turn's end
	verifyChecked sync.Map
	// readyBuildAsked: the change a pull request's ready was refused for as only built (once)
	readyBuildAsked sync.Map
	textCallAsked   sync.Map // thread id → the turn (run_started id) told its reply was a tool call as text (textcall.go)
	// toolDenialAsked: thread id → the turn (run_started id) told it has the tool it said it lacks (tooldenial.go)
	toolDenialAsked sync.Map
	// uncommittedAsked: helpers refused for a report left uncommitted that nothing they were
	// told explains (thread id → their parent's message then, event id: once each; runledger.go)
	uncommittedAsked sync.Map
	checks           workspaceChecks // workspace checks under way, cancelled by a delete (done.go)
	strand           strandWatch     // chats with waiting messages and nothing to start them (stranded.go)
	mwait            modelWaits      // chats waiting for a model that couldn't be reached (modelwait.go)
	starts           workspaceChecks // starts under way, given up by a delete, Stop or Done (startChat)
	phases           startPhases     // where each start under way is, for the apps (startphase.go)
	startAttempts    sync.Map        // chat id → the build attempt its start's build on a machine is (buildattempts.go)
	proofAsks        sync.Map        // chat id → times proofGate refused its report (helperwork.go)
	videoAsked       sync.Map        // chat id → the task (its arrival) proofGate asked for a video in
	reviewAsks       sync.Map        // chat id → verifyAsk: times reviewGate refused its report in a task
	changesMemo      changesMemo     // each chat's last Changes answer (changes.go)
	leads            leadNotes       // what coordinators are told of the user's changes to their agents (leadnote.go)
	cfg              Config
	st               *store.Store
	hub              *Hub
	op               opState // Operator: its own stream, turns and proposals (operator.go)
	mu               sync.Mutex
	rts              map[string]*threadRT                                                                             // live thread runtimes, by thread id
	guests           map[string]*threadRT                                                                             // live consult agents' runtimes, by thread id (no container of their own: consult.go; under mu)
	consultEnds      sync.Map                                                                                         // consult id -> chan int: its host's runner confirmed it ended it (consult.go)
	consultOpenEnds  sync.Map                                                                                         // consult id -> host chat id: an end not confirmed yet, tried again (retryEnds)
	consultWatch     sync.Map                                                                                         // "await:<id>" / "start:<id>": a goroutine on it already (a second restore starts none); "ending:<id>": finishEnd is on it
	consultRetrying  atomic.Bool                                                                                      // retryEnds under way
	consultSeams     *consultSeams                                                                                    // tests: Docker and the config write stood in for (nil: the real ones)
	adviseSeam       func(ctx context.Context, t *store.Thread, m *store.Model, system, brief string) (string, error) // tests: the advisor's guest stood in for (nil: the real one)
	queued           map[string][]Command                                                                             // control for a chat whose runtime is being made (contextactions.go; under mu)
	emitMu           sync.Mutex                                                                                       // keeps event ids and publish order identical
	masks            maskCache                                                                                        // what the masks mask (servermask.go)
	log              *logring.Ring                                                                                    // the server's own log (Config.Log)
	ownLog           bool                                                                                             // the engine made log (Close stops it)
	auth             *AuthManager                                                                                     // device auth (auth.go; nil when the server didn't InitAuth)
	noteSecret       string                                                                                           // what chats' note keys come from (notekey.go; under noteKeyMu)
	locks            sync.Map                                                                                         // "build:<project>" / "memory:<project>" -> *sync.Mutex
	reg              *Registry                                                                                        // the images machines pull (registry.go, imageshare.go)
	push             pusher                                                                                           // the registry's loopback listener for this process's pushes
	imageIDs         sync.Map                                                                                         // image tag -> cachedID (imageshare.go)
	baseJobs         sync.Map                                                                                         // machine id -> *baseJob under way (imageshare.go)
	mreqMu           sync.Mutex                                                                                       // guards mreqs, mreqSeq and mreqGen
	mreqSeq          uint64                                                                                           // in-flight machine requests' ids
	mreqGen          uint64                                                                                           // Owner rotations so far (machines.go machineReqGuard: a request that looked its token up before one checks it again)
	mrefused         map[string]map[string]time.Time                                                                  // machine id -> refusal reason -> when it was last recorded (machines.go machineRotationRefused: guarded by mreqMu)
	mreqs            map[string]map[uint64]context.CancelFunc                                                         // machine id -> its requests in flight (machines.go: an Owner's rotation ends them)

	// project images built on the machines that run them (workerbuilds.go)
	markMu        sync.Mutex
	markKey       []byte                   // the image marks' key (imageMarkKey)
	remoteBuilds  sync.Map                 // build id -> *remoteBuild under way on a machine
	valMu         sync.Mutex               // guards validations
	validations   map[string]*validation   // project id -> its validation build under way
	prewarmMu     sync.Mutex               // guards prewarms, prewarmFailed
	prewarms      map[string]*prewarmQueue // machine id -> its builds ahead of its chats
	prewarmFailed map[string]bool          // "<machine>/<image key>": a build ahead that failed there
	// basePull is the base image in the registry for a machine (tests: a fake); nil: publishBase
	basePull func(ctx context.Context) (*ImagePull, error)

	memIndexed sync.Map      // project id -> true once its memory index was built in this process
	recall     recallState   // memory recalled with messages (memrecall.go)
	embedKick  chan struct{} // wakes the memory embedding worker (memsearch.go)
	// memWriteProbe corrupts a memory file just after it's written (tests only: the write
	// didn't take), proving the readback check rolls it back instead of committing it
	memWriteProbe func(path string)
	// memPreWriteProbe runs before the write itself (tests only: a failed os.WriteFile, which
	// can leave the file truncated); a non-nil error fails the write
	memPreWriteProbe func(path string) error
	// memRestoreProbe corrupts a memory file just after a rollback (tests only: a restore that
	// didn't take), proving the verified rollback reports the failure
	memRestoreProbe func(path string)
	images          *ImageBuilder
	instance        string // this control plane (labels its containers; DataDir/instance)

	machineConns sync.Map        // machine id -> *machineConn
	releases     machineReleases // swbctl for machines on another CPU (machinerelease.go)
	// midTurnDropped: chats a machine's death path took from mid-turn while its machine was
	// away (machines.go): the agent process that said hello then, until the machine reports
	// the chat running again — a machine that doesn't report its turns' state, or whose agent
	// restarted and lost its own, is judged by this.
	midTurnDropped sync.Map // thread id -> machineConn.boot at the drop
	machineStops   sync.Map // thread id -> machineStop: stops not followed by a start (machines.go)
	usageReads     sync.Map // machine id -> *usageRead (hostusage.go)
	storageReads   sync.Map // machine id -> *storageRead (storagereport.go)
	lowDiskAt      sync.Map // machine id -> when it was last tidied for being low on disk (storagereport.go)
	diskSeen       sync.Map // machine id -> diskSeen: its disk at the last reading (the machines list shows it)
	dockerSeen     sync.Map // machine id -> *DockerHost: its Docker at the last reading (the machines list shows it)
	place          placer   // where new chats start (placement.go)
	calls          sync.Map // machine call id -> *pendingCall (machineapi.go)
	embedOnce      sync.Once

	tsMu      sync.Mutex // this computer's Tailscale version, read at most every few minutes (machines.go)
	tsVersion string
	tsAt      time.Time

	skillToolsMu sync.Mutex // a chat's skill-gated tools, read and written whole (skilltools.go)

	statsMu     sync.Mutex
	stats       map[string]ChatStats // thread id -> its context and speed (stats.go)
	permissions sync.Map             // inbox item id -> *pendingPermission (permissions.go)
	retries     sync.Map             // automation id -> no new start before (automations.go)
	runChats    sync.Map             // chat id -> the automation run it is (automations.go)

	tidyRetry sync.Map // project id -> no automatic memory tidy before (memtidy.go)
	// removalTold: project id + "\x00" + repo name -> the coordinator was told that repository
	// left the project, so the notice is said once per removal, not on every sweep (repocleanup.go)
	removalTold sync.Map
	// project id + "/" + repo name -> its mirror (mirrorheal.go): its MirrorPrint when found
	// sound, that a clone of it failed (looked at thoroughly next), its MirrorState
	mirrorPrints, mirrorSuspect, mirrorStates sync.Map
	cloneRetried                              sync.Map // chat id -> its start was tried again after a failed clone (setupfailed.go)
	clock                                     func() time.Time

	checkWorkspace workspaceCheck // tests: instead of workspaceStatus (done.go)
	sweeping       atomic.Bool    // a sweep of finished chats is under way (cleanup.go)
	pullWatching   atomic.Bool    // a look at the open pull requests is under way (pulls.go)
	// pullToken reads a request's host token (tests: a fake host); nil: hostToken
	pullToken      func(ctx context.Context, r store.Repo) (*store.Connection, string, error)
	sweepFrom      int         // where the next sweep starts (the last one ran out of time there)
	acceptedChecks sync.Map    // chat/repo -> acceptedCheck: is its branch in the base or upstream (retention.go)
	blobMu         sync.Mutex  // a blob's file is written or removed with its rows settled (attachments.go)
	web            webSearch   // the SearXNG instance, rate limits and cache (websearch.go)
	bk             backupState // the backup, check or restore under way (backup.go)
	mt             modelTests  // capability tests running and queued (modeltest.go)
	lists          modelLists  // when each provider was last asked for its models (modelfresh.go)

	uploads uploadState // chunked uploads being written or completed (chunkupload.go)
	room    roomState   // the room promised to files streaming in (blobstream.go)
	// freeSpace: the bytes free on the data directory's volume (tests: a fake); nil: statfs
	freeSpace func(path string) (uint64, error)

	previews previewQueue // documents' previews the control plane is making (previews.go)
	// previewRender makes an Office file's PDF (tests: a fake); nil: renderPreview, in a container
	previewRender func(ctx context.Context, ext string, data []byte) (previewMade, error)
	// docText reads a document's text (tests: a fake); nil: documentText, in a container
	docText func(ctx context.Context, ext string, data []byte, limit int) (string, error)
	mediaRT http.RoundTripper // a request's media fetches (tests: a fake host); nil: the default

	// Background work (chat starts, sweeps, titles, tidies…) runs through goBG, so Close can
	// stop it (bgCtx ends) and wait for it; srvWG: the chats' socket servers.
	bgCtx    context.Context
	bgStop   context.CancelFunc
	bgMu     sync.Mutex
	bgClosed bool
	bgWG     sync.WaitGroup
	srvWG    sync.WaitGroup
}

func New(cfg Config, st *store.Store) (*Engine, error) {
	clearSpool(filepath.Join(cfg.DataDir, "tmp")) // bundles left by a crash (chunked uploads stay: chunkupload.go)
	for _, d := range []string{cfg.DataDir, cfg.RunDir, filepath.Join(cfg.DataDir, "blobs"), filepath.Join(cfg.DataDir, "projects"), filepath.Join(cfg.DataDir, "threads"), filepath.Join(cfg.DataDir, "tmp"), filepath.Join(cfg.DataDir, "tmp", "uploads")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	for _, d := range []string{cfg.DataDir, cfg.RunDir} {
		if err := SecureDir(d); err != nil {
			return nil, err
		}
	}
	if cfg.MaxDepth == 0 {
		// Two levels only: the coordinator (or a top-level chat) starts helpers; a helper that
		// needs another agent asks its coordinator, which starts it and relays between them.
		cfg.MaxDepth = 1
	}
	if cfg.MaxActive == 0 {
		cfg.MaxActive = 4
	}
	images := &ImageBuilder{ImagesDir: cfg.ImagesDir, WorkDir: filepath.Join(cfg.DataDir, "build"), SecretDir: filepath.Join(cfg.RunDir, "b")}
	e := &Engine{cfg: cfg, st: st, hub: NewHub(), op: opState{hub: NewHub(), followed: make(chan struct{}, 1)}, rts: map[string]*threadRT{}, images: images, stats: map[string]ChatStats{}, netlog: &NetRecorder{}}
	images.Owner = e.hostLabel // (the instance is read below)
	// The log is cleaned from here on: what the engine logs as it starts (migrations, sweeps)
	// can hold a project's text too.
	if e.log = cfg.Log; e.log == nil {
		e.log, e.ownLog = logring.New(logring.DefaultBytes), true
	}
	e.log.SetClean(e.cleanLog)
	e.reg = NewRegistry(filepath.Join(cfg.DataDir, "registry"))
	e.claude = claudecode.New(cfg.DataDir)
	e.bgCtx, e.bgStop = context.WithCancel(context.Background())
	e.claude.Bind(e.bgCtx) // (a download stops with the server, not with a chat that waited for it)
	if err := e.ensureLocalMachine(); err != nil {
		return nil, err
	}
	e.startVMs()      // (Docker for agents: resources.go; RunResources runs it)
	e.startDevices()  // (Android devices: devices.go; RunDevices runs it)
	e.startBrowsers() // (agents' browser: browser.go; RunBrowsers runs it)
	var err error
	if e.instance, err = instanceID(cfg.DataDir); err != nil {
		return nil, err
	}
	e.initRepoPolicy()
	if err := e.NumberDuplicateConnNames(); err != nil {
		log.Printf("connections: numbering duplicate names: %v", err)
	}
	// (a build the last stop cut isn't left "building": workerbuilds.go; nor its attempt
	// "running": buildattempts.go; nor an answered bootstrap approval without its end:
	// bootstrap_tools.go)
	e.settleInterruptedBuilds()
	e.settleBuildAttempts()
	e.reconcileBootstrapApprovals()
	e.migrateWorkerBuilds()            // (once: this computer keeps only the images its own chats run: workerbuilds.go)
	e.migrateMemoryLayouts()           // (rules out of MEMORY.md, into RULES.md: memlayout.go)
	e.recheckCanvases()                // (once: canvases taken by their marks, checked as a save is now)
	e.sweepParts(true)                 // (part files of uploads that went, and of streams a stop cut: chunkupload.go)
	go e.runNetLog(e.bgCtx)            // (not bgWG: it only ends with bgCtx, and Close writes what is left)
	e.opBoot()                         // (Operator's turns a stop cut, its proposals settled: operator.go)
	if on, _ := e.claudeWanted(); on { // (a pin moved by an update, or a restored server: downloaded before chats need it)
		e.WarmClaude()
		e.syncClaudeModels() // (and its models, which move with it)
	}
	return e, nil
}

// Log is the server's own recent log, its lines masked and scrubbed (GET /api/v1/log).
func (e *Engine) Log() *logring.Ring { return e.log }

// cleanLog is what a message of the server's own log goes through before it's kept: the log
// records text agents wrote (container output, chat titles), from any project, so every
// project's secrets and the server's credentials are masked, and what looks like a secret
// nobody registered is scrubbed.
func (e *Engine) cleanLog(s string) string { return ScrubSecrets(e.ServerMask(AllProjects)(s)) }

// goBG runs f in the background, tracked so Close can wait for it. After Close it doesn't run
// (and goBG reports false): the engine is shutting down.
func (e *Engine) goBG(f func()) bool {
	e.bgMu.Lock()
	defer e.bgMu.Unlock()
	if e.bgClosed {
		return false
	}
	e.bgWG.Add(1) // (under bgMu: never concurrently with Close's Wait starting)
	go func() {
		defer e.bgWG.Done()
		f()
	}()
	return true
}

// Close stops the engine's background work and waits for it to end, then closes the chats'
// socket servers here (no new ones start after). Containers and workspaces are left as they
// are; the store stays open (it's the caller's). Safe to call more than once.
func (e *Engine) Close() {
	e.bgMu.Lock()
	if e.bgClosed {
		e.bgMu.Unlock()
		return
	}
	e.bgClosed = true
	e.bgMu.Unlock()
	e.bgStop()
	e.bgWG.Wait()
	e.closePusher()
	e.mu.Lock()
	for _, rt := range e.rts {
		for _, s := range rt.servers {
			s.Close()
		}
	}
	e.mu.Unlock()
	e.srvWG.Wait()
	e.flushNetLog()
	if e.ownLog {
		e.log.Close()
	}
}

// SecureDir makes sure a directory holding sockets, secrets or data is this user's alone:
// not a link, owned by this user (a directory someone else made in /tmp first is refused),
// and 0700.
func SecureDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.IsDir() || !ok || int(st.Uid) != os.Getuid() {
		return fmt.Errorf("%s must be a directory of this user's (it isn't): remove it or choose another", dir)
	}
	return os.Chmod(dir, 0o700)
}

// instanceID is this control plane's id, made once in its data directory.
func instanceID(dataDir string) (string, error) {
	path := filepath.Join(dataDir, "instance")
	if b, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(b))) == 16 {
		return strings.TrimSpace(string(b)), nil
	}
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	id := hex.EncodeToString(b)
	return id, os.WriteFile(path, []byte(id+"\n"), 0o600)
}

func (e *Engine) Store() *store.Store { return e.st }

// Instance is this control plane's id (DataDir/instance; labels its containers).
func (e *Engine) Instance() string { return e.instance }

func (e *Engine) DataDir() string { return e.cfg.DataDir }
func (e *Engine) Hub() *Hub       { return e.hub }

func (e *Engine) lock(key string) *sync.Mutex {
	m, _ := e.locks.LoadOrStore(key, &sync.Mutex{})
	return m.(*sync.Mutex)
}

// ConfirmationChanged tells the Owner devices' streams a confirmation card changed (the id and
// status only: they read the card itself).
func (e *Engine) ConfirmationChanged(id, status string) {
	e.Emit("", "", "auth_confirmation", map[string]string{"id": id, "status": status}, true)
}

// Emit records an event (unless ephemeral) and fans it out to subscribers.
// Secret values of the project are masked before anything is stored or sent.
func (e *Engine) Emit(projectID, threadID, typ string, payload any, ephemeral bool) *store.Event {
	ev := e.newEvent(projectID, threadID, typ, payload, ephemeral)
	if ephemeral {
		e.hub.Publish(ev)
		return ev
	}
	live := e.liveTodos(ev)
	e.emitMu.Lock() // publish in id order, or SSE clients would skip events
	defer e.emitMu.Unlock()
	if err := e.st.AppendEvent(ev); err != nil {
		log.Printf("emit %s: %v", typ, err)
	}
	e.publishList(ev, live)
	return ev
}

func (e *Engine) newEvent(projectID, threadID, typ string, payload any, ephemeral bool) *store.Event {
	e.workChanged(projectID, typ)
	if typ == "thread" { // its resources that run, as GET /threads has them (resources.go)
		switch t := payload.(type) {
		case *store.Thread:
			if t != nil {
				c := *t
				c.Resources = e.ResourceSummary(t.ID)
				payload = &c
			}
		case store.Thread:
			t.Resources = e.ResourceSummary(t.ID)
			payload = t
		}
	}
	var raw json.RawMessage
	switch p := payload.(type) {
	case json.RawMessage:
		raw = p
	case []byte:
		raw = p
	default:
		b, err := json.Marshal(p)
		if err != nil {
			b = []byte(`{}`)
		}
		raw = b
	}
	return &store.Event{ProjectID: projectID, ThreadID: threadID, Type: typ, Payload: e.mask(projectID, raw), Ephemeral: ephemeral}
}

// emitBatch holds events to Emit together (a runner's batch, ctl.go): stored in one
// transaction and published after it, in the order they were queued, ephemeral ones too (a
// delta never overtakes the text before it). Whoever queues flushes before anything else may
// emit or read the chat's events, so nothing reaches the store or the apps out of order.
type emitBatch struct{ evs []*store.Event }

func (e *Engine) queueEmit(b *emitBatch, projectID, threadID, typ string, payload any, ephemeral bool) {
	b.evs = append(b.evs, e.newEvent(projectID, threadID, typ, payload, ephemeral))
}

func (e *Engine) flushEmits(b *emitBatch) {
	if len(b.evs) == 0 {
		return
	}
	evs := b.evs
	b.evs = nil
	var durable []*store.Event
	live := make([]json.RawMessage, len(evs))
	for i, ev := range evs {
		if !ev.Ephemeral {
			durable = append(durable, ev)
			live[i] = e.liveTodos(ev)
		}
	}
	e.emitMu.Lock()
	defer e.emitMu.Unlock()
	if err := e.st.AppendEvents(durable); err != nil {
		log.Printf("emit %d events: %v", len(durable), err)
	}
	for i, ev := range evs {
		e.publishList(ev, live[i])
	}
}

// secretValues: the forms of a project's secrets to mask, longest first (cached until a
// credential changes: Store.CredentialsVersion).
func (e *Engine) secretValues(projectID string) []string {
	vals, _ := e.masks.get(e, maskKey{false, projectID}, func() ([]string, error) {
		secs, err := e.st.Secrets(projectID)
		if err != nil { // (not kept: read again on the next call; until then, the forms made last)
			return nil, err
		}
		return sortForms(secretsForms(secs)), nil
	})
	return vals
}

// secretsForms: the forms of secrets' values to mask.
func secretsForms(secs []store.Secret) []string {
	var vals []string
	for _, x := range secs {
		if x.Scope == store.ScopeRegistry { // (a registry login: its password, not the envelope it's kept in)
			for _, v := range store.RegistrySecretValues(x.Value) {
				vals = append(vals, secretForms(v)...)
			}
			continue
		}
		vals = append(vals, secretForms(x.Value)...)
	}
	return vals
}

// sortForms puts forms longest first, so a value that contains another is masked whole, and
// drops repeats.
func sortForms(vals []string) []string {
	slices.SortFunc(vals, compareForms)
	return slices.Compact(vals)
}

// compareForms is sortForms' order.
func compareForms(a, b string) int { return cmp.Or(len(b)-len(a), strings.Compare(a, b)) }

// secretForms: what to mask for a secret value. The value itself, the lines of a multi-line
// one (a key file: logs print it a line at a time, behind prefixes), both also as they stand in a
// JSON string, and in JSON inside one (a tool call's input is JSON, and may send some), and its
// base64 and URL encodings (as a tool may print it). Shorter pieces than 6 characters would
// mask ordinary words, so they're left alone: masking is a safety net, not a guarantee.
func secretForms(v string) []string {
	var out []string
	add := func(s string) {
		if len(s) >= 6 {
			out = append(out, s)
			for range 3 {
				j := inJSONString(s)
				if j == s {
					break
				}
				out, s = append(out, j), j
			}
		}
	}
	add(v)
	if strings.Contains(v, "\n") {
		for _, l := range strings.Split(v, "\n") {
			if l = strings.TrimSpace(l); len(l) >= 12 { // (not "-----END" lines and the like)
				add(l)
			}
		}
	}
	if len(v) >= 6 {
		add(strings.TrimRight(base64.StdEncoding.EncodeToString([]byte(v)), "="))
		add(strings.TrimRight(base64.URLEncoding.EncodeToString([]byte(v)), "="))
		if q := url.QueryEscape(v); q != v {
			add(q)
		}
	}
	return out
}

// inJSONString is s as JavaScript's JSON.stringify writes it, without the quotes around it.
func inJSONString(s string) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if enc.Encode(s) != nil {
		return s
	}
	j := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSuffix(b.String(), "\n"), `"`), `"`)
	return strings.NewReplacer(`\u2028`, "\u2028", `\u2029`, "\u2029").Replace(j)
}

// mask replaces secret values inside the JSON payload's string values (never keys).
func (e *Engine) mask(projectID string, raw json.RawMessage) json.RawMessage {
	if projectID == "" {
		return raw
	}
	return maskPayload(raw, e.secretValues(projectID))
}

// maskPayload masks the values in a JSON payload, decoding it only when one may be there.
func maskPayload(raw json.RawMessage, vals []string) json.RawMessage {
	if len(vals) == 0 || (!maskMayMatch(raw, vals) && !bytes.Contains(raw, []byte(" more chars)"))) {
		return raw
	}
	return maskJSON(raw, vals)
}

// cutMark is the runner's mark where it cut a tool call's input or output for the record
// (runner/toolcall.ts recordOutput, runner/main.ts clip). A secret the cut runs through is in
// the record only in part, on either side of the mark: no longer whole, so masking it whole
// misses it.
var cutMark = lazyRegexp(`\n…\(\d+ more chars\)(…\n)?`)

// minCutPart: the shortest part of a secret masked at a cut (shorter would mask ordinary text).
const minCutPart = 4

// maskAtCuts masks the parts of secret values that end just before a cut mark in s, or start
// just after it.
func maskAtCuts(s string, vals []string) string {
	locs := cutMark.FindAllStringIndex(s, -1)
	for i := len(locs) - 1; i >= 0; i-- {
		before, mark, after := s[:locs[i][0]], s[locs[i][0]:locs[i][1]], s[locs[i][1]:]
		for _, v := range vals {
			for k := len(v) - 1; k >= minCutPart; k-- {
				if strings.HasSuffix(before, v[:k]) {
					before = before[:len(before)-k] + secretMark
					break
				}
			}
			for k := len(v) - 1; k >= minCutPart && after != ""; k-- {
				if strings.HasPrefix(after, v[len(v)-k:]) {
					after = secretMark + after[k:]
					break
				}
			}
		}
		s = before + mark + after
	}
	return s
}

// maskMayMatch tells whether a string in the JSON can hold one of the values, without
// decoding it: false only when sure. With no \u or \/ escape in it, a value without '"',
// '\', control characters or U+FFFD can appear in a decoded string only where it appears in
// the JSON as it is (every other escape stands for one of those characters).
func maskMayMatch(raw []byte, vals []string) bool {
	if bytes.Contains(raw, []byte(`\u`)) || bytes.Contains(raw, []byte(`\/`)) {
		return true
	}
	for _, v := range vals {
		if !plainInJSON(v) || bytes.Contains(raw, []byte(v)) {
			return true
		}
	}
	return false
}

func plainInJSON(v string) bool {
	if !utf8.ValidString(v) {
		return false
	}
	for _, r := range v {
		if r < 0x20 || r == '"' || r == '\\' || r == utf8.RuneError {
			return false
		}
	}
	return true
}

// maskJSON replaces the values inside the JSON's string values (decoding it).
func maskJSON(raw json.RawMessage, vals []string) json.RawMessage {
	return MapJSONStrings(raw, func(s string) string { return maskString(s, vals) })
}

// maskString replaces the values in s, and their parts at a cut mark.
func maskString(s string, vals []string) string {
	for _, v := range vals {
		if strings.Contains(s, v) {
			s = strings.ReplaceAll(s, v, secretMark)
		}
	}
	if strings.Contains(s, " more chars)") {
		s = maskAtCuts(s, vals)
	}
	return s
}

// MapJSONStrings applies f to every string value in a JSON document (never to keys). The
// document comes back as it was when f changed none of them, or when it isn't JSON.
func MapJSONStrings(raw json.RawMessage, f func(string) string) json.RawMessage {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return raw
	}
	changed := false
	var walk func(any) any
	walk = func(x any) any {
		switch t := x.(type) {
		case string:
			if m := f(t); m != t {
				changed = true
				return m
			}
			return t
		case map[string]any:
			for k, vv := range t {
				t[k] = walk(vv)
			}
		case []any:
			for i, vv := range t {
				t[i] = walk(vv)
			}
		}
		return x
	}
	v = walk(v)
	if !changed {
		return raw
	}
	b, err := json.Marshal(v)
	if err != nil {
		return raw
	}
	return b
}

// maskText masks secret values in plain text (build logs).
func (e *Engine) maskText(projectID, s string) string {
	return maskString(s, e.secretValues(projectID))
}

func (e *Engine) projectDir(id string) string { return filepath.Join(e.cfg.DataDir, "projects", id) }
func (e *Engine) threadDir(id string) string  { return filepath.Join(e.cfg.DataDir, "threads", id) }
func (e *Engine) memoryDir(id string) string  { return filepath.Join(e.projectDir(id), "memory") }
func (e *Engine) sockDir(threadID string) string {
	return filepath.Join(e.cfg.RunDir, "t", threadID)
}

// BlobPath is where a blob's bytes live on disk.
func (e *Engine) BlobPath(sha string) string { return filepath.Join(e.cfg.DataDir, "blobs", sha) }

// ---------- hub ----------

// Sub is one event subscriber. If its buffer fills, Lagged is set and the subscriber
// must re-read stored events from the database (ephemeral deltas are simply dropped).
type Sub struct {
	C       chan *store.Event
	project string
	device  string // the device whose connection this is ("" : the machine's, or none); revoked with it
	owner   bool   // the device is an Owner: it gets ownerOnly events
	lagged  atomic.Bool
	wire    bool // (SubscribeWire: it sends the events' JSON on)
}

func (s *Sub) TakeLagged() bool { return s.lagged.Swap(false) }

type Hub struct {
	mu   sync.Mutex
	subs map[*Sub]struct{}
}

func NewHub() *Hub { return &Hub{subs: map[*Sub]struct{}{}} }

func (h *Hub) Subscribe(projectID string) *Sub {
	return h.add(&Sub{project: projectID})
}

// add registers s whole (Publish reads its fields under h.mu).
func (h *Hub) add(s *Sub) *Sub {
	s.C = make(chan *store.Event, 2048)
	h.mu.Lock()
	h.subs[s] = struct{}{}
	h.mu.Unlock()
	return s
}

// SubscribeWire is Subscribe for a subscriber that sends the events on as JSON (the event
// stream): each event is encoded once, into its Wire, for all of them.
func (h *Hub) SubscribeWire(projectID string) *Sub {
	return h.add(&Sub{project: projectID, wire: true})
}

func (h *Hub) Unsubscribe(s *Sub) {
	h.mu.Lock()
	delete(h.subs, s)
	h.mu.Unlock()
}

// SubscribeWireDevice is SubscribeWire for a connection that belongs to a device (so revoking
// the device closes it): a device whose token is revoked — or demoted out of the scope the
// stream serves — must not keep reading events or Operator's stream.
func (h *Hub) SubscribeWireDevice(device, projectID string, owner bool) *Sub {
	return h.add(&Sub{project: projectID, device: device, owner: owner, wire: true})
}

// ownerOnly are the event types only Owner devices' streams get: a confirmation card is an
// Owner's to answer, and a Device-scope phone must not learn one exists.
var ownerOnly = map[string]bool{"auth_confirmation": true}

// OwnerDevicesOnline counts the Owner devices other than except with an open stream.
func (h *Hub) OwnerDevicesOnline(except string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	seen := map[string]bool{}
	for s := range h.subs {
		if s.owner && s.device != "" && s.device != except {
			seen[s.device] = true
		}
	}
	return len(seen)
}

// MarkDeviceOwner marks a promoted device's open connections as an Owner's (a demoted device's
// are closed instead: CloseDeviceDemoted).
func (h *Hub) MarkDeviceOwner(device string) {
	if device == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		if s.device == device {
			s.owner = true
		}
	}
}

// CloseDevice closes the connections of one device (revoking it) and tells each of them its
// token is gone, so a client sees the stream end and re-pairs rather than hang.
func (h *Hub) CloseDevice(device string) {
	h.closeDevice(device, "auth.revoked")
}

// CloseDeviceDemoted closes a device's streams the way CloseDevice does, telling each why
// (its Owner access changed; its device-scope use goes on: the client reconnects what it may).
func (h *Hub) CloseDeviceDemoted(device string) {
	h.closeDevice(device, "auth.demoted")
}

func (h *Hub) closeDevice(device, event string) {
	if device == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		if s.device != device {
			continue
		}
		delete(h.subs, s)
		select {
		case s.C <- &store.Event{Type: event}:
		default:
		}
		close(s.C)
	}
}

func (h *Hub) Publish(ev *store.Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		if s.project != "" && ev.ProjectID != "" && s.project != ev.ProjectID {
			continue // events without a project (connections) go to everyone
		}
		if !s.owner && ownerOnly[ev.Type] {
			continue
		}
		if s.wire && ev.Wire == nil { // (set before the event goes to anyone: then only read)
			ev.Wire, _ = json.Marshal(ev)
		}
		select {
		case s.C <- ev:
		default:
			if ev.ID > 0 {
				s.lagged.Store(true)
			}
		}
	}
}
