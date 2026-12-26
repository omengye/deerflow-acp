package harness

// Inspect both facts before approving a similar pair. Previews never copy text.
type MemorySleepPreview struct {
	ScopeRevision int64                  `json:"scopeRevision"`
	Candidates    []MemorySleepCandidate `json:"candidates"`
	Truncated     bool                   `json:"truncated,omitempty"`
}
type MemorySleepCandidate struct {
	Reason          string `json:"reason"`
	ArchiveID       string `json:"archiveId"`
	ArchiveRevision int64  `json:"archiveRevision"`
	KeepID          string `json:"keepId,omitempty"`
	KeepRevision    int64  `json:"keepRevision,omitempty"`
}
