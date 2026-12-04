package harness

// ExternalDelivery is task-owned evidence. A worktree comparison includes any
// other writer to the same directory during the observation interval.
type ExternalDelivery struct {
	Agent        string               `json:"agent"`
	Workspace    string               `json:"workspace"`
	LastActivity string               `json:"lastActivity,omitempty"`
	Changes      []ExternalFileChange `json:"changes,omitempty"`
	Tests        []ExternalTest       `json:"tests,omitempty"`
	Note         string               `json:"note,omitempty"`
	Finished     bool                 `json:"finished,omitempty"`
	ChangeCount  *int                 `json:"changeCount,omitempty"`
	TestOutcome  *string              `json:"testOutcome,omitempty"`
}

type ExternalFileChange struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
	Diff string `json:"diff,omitempty"`
}

type ExternalTest struct {
	Command  string `json:"command"`
	Status   string `json:"status,omitempty"`
	ExitCode *int   `json:"exitCode,omitempty"`
}
