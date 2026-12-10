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

type Node struct {
	Alias        string
	Route        string
	Bastion      string
	Connection   string
	Access       string
	Detail       string
	ConnectedAt  time.Time
	ProbeAt      time.Time
	ProbeTook    time.Duration
	GPUKnown     bool
	GPUVendor    string
	GPUAvailable int
	GPUTotal     int
	GPUUpdatedAt time.Time
	GPUError     string
	GPUFromHost  string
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

type Status struct {
	// State is stopped, starting, running, or stopping.
	State          string
	URL            string
	RemoteAuth     bool
	GPUPollSeconds int
	Nodes          []Node
	Bastions       []Bastion
	Activity       []Activity
}

type Skill struct {
	ID              string
	Name            string
	Description     string
	Origin          string
	Path            string
	Editable        bool
	SupportingFiles []string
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
	InstallClient(target string) (string, error)
	TestNode(context.Context, string) (string, error)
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
