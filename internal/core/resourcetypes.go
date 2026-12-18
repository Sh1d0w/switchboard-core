package core

// Chat resources: what heavy thing a chat holds on its machine beside its container (today
// one kind, "docker": its Docker in a small VM, internal/chatvm). The machine that holds them
// is their source of truth and reports them (resources.go); the apps read them as this
// shape (docs/site/reference/client-contract.md, "Chat resources").

// Resource states.
const (
	ResPreparing = "preparing" // its machine downloads or builds what it needs (Progress)
	ResStarting  = "starting"
	ResRunning   = "running"
	ResStopping  = "stopping"
	ResStopped   = "stopped" // not running; its disk is kept
	ResFailed    = "failed"  // Reason says why
)

// Who or what stopped a resource (Resource.By).
const (
	ByIdle    = "idle"
	ByChat    = "chat" // the chat stopped, was archived, done or deleted
	ByUser    = "user"
	ByAgent   = "agent"
	ByMachine = "machine" // a restart, low disk
	ByError   = "error"
)

// Resource is one chat resource. Sizes in bytes, times in ms since the epoch.
type Resource struct {
	ID         string       `json:"id"` // <thread>/<kind>
	Kind       string       `json:"kind"`
	ThreadID   string       `json:"thread_id"`
	ProjectID  string       `json:"project_id"`
	MachineID  string       `json:"machine_id"`
	Machine    string       `json:"machine"`
	State      string       `json:"state"`
	Reason     string       `json:"reason,omitempty"`
	By         string       `json:"by,omitempty"`
	Progress   *ResProgress `json:"progress,omitempty"`
	StartedAt  int64        `json:"started_at,omitempty"`
	LastUsedAt int64        `json:"last_used_at,omitempty"`
	StoppedAt  int64        `json:"stopped_at,omitempty"`
	Memory     *ResMemory   `json:"memory,omitempty"`
	CPUs       int          `json:"cpus,omitempty"`
	Disk       ResDisk      `json:"disk"`
	Stops      *ResStops    `json:"stops,omitempty"`
	// Detail is the kind's detail: the docker kind's here, the android kind's in Device, the
	// browser kind's in Browser; each goes out as "detail" (MarshalJSON, devices.go)
	Detail  *DockerDetail  `json:"-"`
	Device  *DeviceDetail  `json:"-"`
	Browser *BrowserDetail `json:"-"`
	Stale   bool           `json:"stale,omitempty"`
	Now     int64          `json:"now,omitempty"`
}

// ResProgress is a preparation's step. Unit is "bytes" or "steps"; Total 0: not known yet.
type ResProgress struct {
	Step  string           `json:"step"` // packages | image | disk
	Text  string           `json:"text"`
	Done  int64            `json:"done"`
	Total int64            `json:"total"`
	Unit  string           `json:"unit"`
	Steps []string         `json:"steps,omitempty"` // the preparation's steps, in order (its first report)
	Took  map[string]int64 `json:"took,omitempty"`  // ms each finished step took
}

type ResMemory struct {
	Used  int64 `json:"used"`
	Limit int64 `json:"limit"`
}

// ResDisk: Own is what freeing this resource frees; Shared what it builds on (SharedID),
// counted once in totals.
type ResDisk struct {
	Own      int64  `json:"own"`
	Shared   int64  `json:"shared"`
	SharedID string `json:"shared_id,omitempty"`
}

// ResStops is when it stops on its own: Rule "idle" (AfterS seconds without use) or "chat".
type ResStops struct {
	Rule   string `json:"rule"`
	AfterS int    `json:"after_s,omitempty"`
	At     int64  `json:"at,omitempty"`
	Text   string `json:"text"`
}

// DockerDetail is the docker kind's detail.
type DockerDetail struct {
	Tier       string   `json:"tier"` // vm | compose
	Containers int      `json:"containers"`
	Ports      []uint16 `json:"ports"`
}

// SharedItem is what a machine holds for many chats: the sandbox image, a project's
// prepared disk.
type SharedItem struct {
	ID         string       `json:"id"`
	Kind       string       `json:"kind"` // docker-image | docker-cache | docker-disk
	ProjectID  string       `json:"project_id,omitempty"`
	MachineID  string       `json:"machine_id"`
	Machine    string       `json:"machine"`
	State      string       `json:"state"` // preparing | ready | failed
	Reason     string       `json:"reason,omitempty"`
	Progress   *ResProgress `json:"progress,omitempty"`
	Disk       int64        `json:"disk"`
	UsedBy     int          `json:"used_by"`
	PreparedAt int64        `json:"prepared_at,omitempty"`
	Stale      bool         `json:"stale,omitempty"`
	// the android kinds': the API level (android-system), the device shapes whose base device
	// is made, when a device last used it, and whether Settings keeps it ready
	API        int      `json:"api,omitempty"`
	Profiles   []string `json:"profiles,omitempty"`
	LastUsedAt int64    `json:"last_used_at,omitempty"`
	Kept       bool     `json:"kept,omitempty"`
	Disks      int      `json:"disks,omitempty"` // chats' device disks that build on it (it isn't tidied under them)
	// Chrome: the browser-root's Chrome version
	Chrome string `json:"chrome,omitempty"`
}

// ResTotals sums a list: shared items once each.
type ResTotals struct {
	Running     int   `json:"running"`
	Resources   int   `json:"resources"`
	MemoryUsed  int64 `json:"memory_used"`
	MemoryLimit int64 `json:"memory_limit"`
	DiskOwn     int64 `json:"disk_own"`
	DiskShared  int64 `json:"disk_shared"`
}

// Capability is what a machine can run, per kind.
type Capability struct {
	Docker  *DockerCapability  `json:"docker,omitempty"`
	Android *AndroidCapability `json:"android,omitempty"`
	Browser *BrowserCapability `json:"browser,omitempty"`
}

// DockerCapability: Tier vm (a VM per chat), compose (a compose-only Docker), none (Reason
// says why; Fix, when the user can fix it: "kvm" (the KVM device), "packages").
type DockerCapability struct {
	Tier   string `json:"tier"`
	Reason string `json:"reason,omitempty"`
	Fix    string `json:"fix,omitempty"`
	// Docs: the how-to page about the cause (How to fix); Command: the root command that
	// fixes it on that computer, to copy (fix kvm or packages)
	Docs    string `json:"docs,omitempty"`
	Command string `json:"command,omitempty"`
	// Offer "compose": tier none for want of KVM, but the machine can run Docker without a VM
	// (the compose tier) once its owner turns it on (the machine's docker_no_vm).
	Offer string `json:"offer,omitempty"`
	// RegistryLogins: its image cache takes the projects' registry logins (registrylogins.go).
	// false: it runs an older Switchboard, and is never sent any ("update this machine").
	RegistryLogins bool `json:"registry_logins"`
}

// ResourceReport is a machine's whole report: its resources, shared items and capability.
type ResourceReport struct {
	Resources  []Resource   `json:"resources"`
	Shared     []SharedItem `json:"shared"`
	Capability Capability   `json:"capability"`
}

// Totals sums resources and shared items.
func Totals(rs []Resource, sh []SharedItem) ResTotals {
	var t ResTotals
	for _, r := range rs {
		t.Resources++
		if r.State == ResRunning || r.State == ResStarting || r.State == ResStopping {
			t.Running++
			if r.Memory != nil {
				t.MemoryUsed += r.Memory.Used
				t.MemoryLimit += r.Memory.Limit
			}
		}
		t.DiskOwn += r.Disk.Own
	}
	for _, s := range sh {
		t.DiskShared += s.Disk
	}
	return t
}
