package harness

// SessionSelection stores the user's choices separately from the resolved
// Session.Model and Session.ReasoningEffort. It never contains a system prompt.
type SessionSelection struct {
	// AutomationScope is pinned by the host, never by the model or ACP client.
	AutomationScope string       `json:"automationScope,omitempty"`
	ReadOnly        bool         `json:"readOnly,omitempty"`
	Role            string       `json:"role,omitempty"`
	RoleRevision    string       `json:"roleRevision,omitempty"`
	ModelOverride   string       `json:"modelOverride,omitempty"`
	EffortOverride  string       `json:"effortOverride,omitempty"`
	ModelSource     string       `json:"modelSource,omitempty"`
	EffortSource    string       `json:"effortSource,omitempty"`
	RouteRevision   string       `json:"routeRevision,omitempty"`
	Team            *TeamBinding `json:"team,omitempty"`
}

type TeamBinding struct {
	PermissionCeiling string             `json:"permissionCeiling,omitempty"`
	ToolPolicyDigest  string             `json:"toolPolicyDigest,omitempty"`
	SkillPolicyDigest string             `json:"skillPolicyDigest,omitempty"`
	ModelSettings     AgentModelSettings `json:"modelSettings"`
	OwnerDigest       string             `json:"ownerDigest,omitempty"`
	RequestDigest     string             `json:"requestDigest,omitempty"`
	ScopeID           string             `json:"scopeId"`
	RequestID         string             `json:"bindRequestId"`
	ExecutionKind     string             `json:"executionKind"`
	StepPurpose       string             `json:"stepPurpose,omitempty"`
	ArtifactRevision  string             `json:"artifactRevision,omitempty"`
	NodeID            string             `json:"nodeId,omitempty"`
	WorkspaceKey      string             `json:"workspaceKey,omitempty"`
	BindingID         string             `json:"bindingId,omitempty"`
	PlanDigest        string             `json:"planDigest,omitempty"`
	BindingDigest     string             `json:"bindingDigest,omitempty"`
	ResourceIdentity  string             `json:"resourceIdentity,omitempty"`
	Seat              string             `json:"seat,omitempty"`
	ReadWorkspace     bool               `json:"readWorkspace"`
	// Directory listing alone does not authorize reading script bodies.
	ReadFile         bool     `json:"readFile,omitempty"`
	WriteFiles       []string `json:"writeFiles,omitempty"`
	WriteDirectories []string `json:"writeDirectories,omitempty"`
	WebTools         []string `json:"webTools,omitempty"`
	MCPServers       []string `json:"mcpServers,omitempty"`
	ExtraTools       []string `json:"extraTools,omitempty"`
	DelegateTo       []string `json:"delegateTo,omitempty"`
}

func (b TeamBinding) ReviewOnly() bool {
	return b.Seat == "reviewer" || b.StepPurpose == "review" || b.StepPurpose == "fact_check"
}

func (x Session) Coordinates() bool { return x.Team != nil && x.Team.ExecutionKind == "coordinate" }

type RoleInfo struct {
	Value           string `json:"value"`
	Description     string `json:"description"`
	Usage           string `json:"usage"`
	Builtin         bool   `json:"builtin"`
	Model           string `json:"model"`
	ReasoningEffort string `json:"reasoningEffort"`
	Revision        string `json:"roleRevision"`
}

type SessionResolver interface {
	SessionRoles(team bool) []RoleInfo
	ResolveSession(Session) (Session, error)
}
