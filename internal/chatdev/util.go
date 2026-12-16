package chatdev

import "github.com/Sh1d0w/switchboard-core/internal/sidecar"

// Who or what stopped a device (the resource's `by`, as the Docker VM's).
const (
	ByAgent   = "agent"
	ByUser    = "user"
	ByIdle    = "idle"
	ByChat    = "chat"
	ByMachine = "machine"
	ByError   = "error"
)

// (the helpers devices share with the browser: internal/sidecar)
var (
	randomHex       = sidecar.RandomHex
	writeFileAtomic = sidecar.WriteFileAtomic
	io64k           = sidecar.IO64k
	cgroupMemory    = sidecar.CgroupMemory
	memoryCapped    = sidecar.MemoryCapped
	lookupUser      = sidecar.LookupUser
	listenUnix      = sidecar.ListenUnix
	dialUnix        = sidecar.DialUnix
	dialBeneath     = sidecar.DialBeneath
	openFileBeneath = sidecar.OpenFileBeneath
	removeBeneath   = sidecar.RemoveBeneath
)
