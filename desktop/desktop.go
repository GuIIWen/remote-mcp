package desktop

import (
	"context"
	"errors"
	"time"
)

// PromptFunc returns one operator-supplied password or verification response.
type PromptFunc func(context.Context, string, bool) (string, error)

// ErrPromptCanceled represents a dismissed or interrupted authentication prompt.
var ErrPromptCanceled = errors.New("authentication prompt canceled")

type GPUCard struct {
	Index         int
	UsedMiB       int
	TotalMiB      int
	UsedPct       int
	Free          bool
	State         string // "", "candidate", "blocked", "unknown"
	LeaseState    string // "", "none", "unchecked", "stale", "active", "cleanup_pending", "unknown"
	ManagedJobID  string
	LeaseOwner    string
	UnknownReason string
}

type GPUProcess struct {
	PID         int
	Cards       []int
	UsedMiB     int
	User        string
	OSUser      string
	Container   string
	ContainerID string
	Command     string
}

type Node struct {
	Alias                string
	Route                string
	Bastion              string
	Connection           string
	Access               string
	Detail               string
	ConnectedAt          time.Time
	ProbeAt              time.Time
	ProbeTook            time.Duration
	GPUKnown             bool
	GPUVendor            string
	GPUAvailable         int
	GPUTotal             int
	GPUUpdatedAt         time.Time
	GPUError             string
	GPUFromHost          string
	GPUProcessIncomplete bool
	GPUFreshness         string // "", "known", "stale", "error", "never_polled"
	GPULeaseState        string // "", "none", "unchecked", "stale", "active", "cleanup_pending", "unknown"
	GPUCandidateCount    int
	GPUBlockedCount      int
	GPUUnknownCount      int
	GPUTruthEvaluated    bool
	GPUCards             []GPUCard
	GPUProcesses         []GPUProcess
}

type Bastion struct {
	Name        string
	Connected   bool
	ConnectedAt time.Time
	Detail      string
	Affected    []string
}

type Activity struct {
	At     time.Time
	Alias  string
	Action string
	Result string
	Detail string
}

type ManagedJob struct {
	JobID                string
	PhysicalHost         string
	GPUIDs               []int
	Owner                string
	State                string
	LeaseState           string
	ExpiresAt            string
	Question             string
	CleanupError         string
	AutoReclaimSupported bool
	OwnershipMismatch    bool
}

type Status struct {
	// State is stopped, starting, running, or stopping.
	State              string
	URL                string
	RemoteAuth         bool
	RemoteAuthOverride bool
	ConfigIsExample    bool
	GPUPollSeconds     int
	Nodes              []Node
	Bastions           []Bastion
	Jobs               []ManagedJob
	Activity           []Activity
}

type Skill struct {
	ID              string
	Name            string
	Description     string
	Origin          string
	Path            string
	ReadOnly        bool
	Editable        bool
	SupportingFiles []string
}

// HostKeyMismatch describes a target host whose SSH host key changed from known_hosts.
type HostKeyMismatch struct {
	Target         string
	Endpoint       string
	Location       string
	OldFingerprint string
	NewFingerprint string
}

// HostKeyConfirmFunc asks the operator whether to replace a changed host key and continue.
type HostKeyConfirmFunc func(context.Context, HostKeyMismatch) bool

// SSHKeyTarget represents one host to provision or import in a batch run.
type SSHKeyTarget struct {
	Alias   string
	Host    string
	Port    int
	User    string
	FromCfg bool
}

// SSHKeySetupRequest describes a batch passwordless SSH setup and/or config import run.
type SSHKeySetupRequest struct {
	// Mode: "local-direct", "local-bastion", or "bastion-hop".
	Mode                    string
	Bastion                 string
	User                    string
	DefaultPort             int
	Password                string
	KeyPath                 string
	AutoGenKey              bool
	ConfigOnly              bool
	SaveToConfig            bool
	ConfigAuth              string // "key" or "password"
	ConfigAccess            string // "full", "read_only", or "keep"
	AddToAllowlist          bool
	OverwriteExistingPolicy bool // when true, also overwrite existing nodes' access and add them to allowlist
	Targets                 []SSHKeyTarget
}

// SSHKeyTargetResult holds the outcome for one target in a batch run.
type SSHKeyTargetResult struct {
	Alias       string
	Target      string
	OK          bool
	Detail      string
	Error       string
	ConfigSaved bool
}

// SSHKeySetupSummary summarizes a completed batch run.
type SSHKeySetupSummary struct {
	Total       int
	Succeeded   int
	Failed      int
	ConfigSaved int
	ConfigMsg   string
	Results     []SSHKeyTargetResult
}

// Backend owns service and storage state. The UI calls its methods from background
// goroutines, so it must synchronize shared state and honor canceled contexts.
type Backend interface {
	AutoStart() bool
	Relaunch(autoStart bool) error
	Start(prompt PromptFunc, logf func(string)) (string, error)
	Stop() error
	Status() Status
	SetRemoteAuth(bool) error
	CurrentPort() int
	SetPort(int) (string, error)
	CurrentGPUPollInterval() int
	SetGPUPollInterval(int) (string, error)
	RefreshGPU(context.Context) (string, error)
	RefreshNodeGPU(context.Context, string) (string, error)
	RefreshJobs(context.Context) (string, error)
	StopJob(ctx context.Context, host, jobID string) (string, error)
	SetupSSHKeys(ctx context.Context, req SSHKeySetupRequest, confirm HostKeyConfirmFunc, progress func(SSHKeyTargetResult)) (SSHKeySetupSummary, error)
	InstallClient(target string) (string, error)
	TestNode(context.Context, string) (string, error)
	TestDraftConnection(ctx context.Context, rawTOML, section, name string, prompt PromptFunc) (string, error)
	TestAll(context.Context) (string, error)
	ReconnectNode(context.Context, string) (string, error)
	DeleteNode(context.Context, string) (string, error)
	ReconnectBastion(context.Context, string) (string, error)
	ReconnectAll(context.Context) (string, error)
	LoadConfig() (string, error)
	SaveConfig(string) (string, error)
	ListSkills() ([]Skill, error)
	SkillsDir() (string, error)
	ReadSkill(id string) (description, body string, err error)
	SaveSkill(id, name, description, body string) error
	ImportSkill(path string, replace bool) error
	DeleteSkill(string) error
}
