package adapter

import (
	"context"
	"time"
)

type EnvHandle struct {
	ID               string
	ConnectionString string
	Class            string // combination of 3 architecture axes
	CreatedAt        time.Time
	StateLoadTime    time.Duration
	StateRef         StateRef
	AdapterState     map[string]string
}

type ResourceLimits struct {
	CPU    int
	RAM    int
	DiskGB int
}

type ConnectionConfig struct {
	Port int
	host string
}

// infra
type CreateConfig struct {
	DBVersion  string
	Resources  ResourceLimits   // CPU, RAM, disk
	Connection ConnectionConfig // port, host
	Isolation  string           // shared_kernel, own_kernel, managed
	Mode       string           // cold, warm
	Timeout    time.Duration
}

type EnvSpec struct {
	State        StateRef     // S - prepared state
	Config       CreateConfig // C - creation context
	AdapterState map[string]string
}

type StateRef struct {
	ID      string
	Kind    string // "empty", "dump", "docker_image"
	Locator string // path to dump, snapshot name, image ID
}

// optional
type Restorable interface {
	RestoreEnv(ctx context.Context, h EnvHandle, s StateRef) error
}

type Snapshotable interface {
	Snapshot(ctx context.Context, h EnvHandle, id string) (StateRef, error)
}

type ReferenceProvider interface {
	// Reference returns the immutable source state used as the correctness etalon
	Reference(ctx context.Context, spec EnvSpec) (EnvHandle, error)
}

type DatabaseAdapter interface {
	Name() string
	CreateEnv(ctx context.Context, s EnvSpec) (EnvHandle, error)
	DeleteEnv(ctx context.Context, h EnvHandle) error
}

// ProcessRestarter restarts the running environment without recreating its
// logical database state. Implementations must preserve the writable storage.
type ProcessRestarter interface {
	RestartEnv(ctx context.Context, h EnvHandle) error
}

// ReuseDescription documents what remains available across repeated creates
// and what work is performed for every environment. It is descriptive
// metadata, not a measured performance claim.
type ReuseDescription struct {
	Retained []string `json:"retained_between_cycles"`
	PerCycle []string `json:"performed_each_cycle"`
	Caveats  []string `json:"interpretation_limits"`
}

// ReuseDescriber is an optional interface implemented by adapters that can
// explain the resources reused by the S6 repeated-creation scenario.
type ReuseDescriber interface {
	ReuseDescription(spec EnvSpec) ReuseDescription
}
