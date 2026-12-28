package job

// QueueInfo is a point-in-time explanation, never an input to admission.
// List responses omit the holders and estimate to avoid repeating the same
// large pool for every row in the page.
type QueueInfo struct {
	Position     int           `json:"position"`
	PoolPosition int           `json:"pool-position"`
	ElapsedMS    int64         `json:"elapsed-ms"`
	Used         int           `json:"used"`
	Capacity     int           `json:"capacity"`
	Reasons      []string      `json:"reasons"`
	WorkspaceID  string        `json:"workspace-id,omitempty"`
	Holders      []QueueHolder `json:"holders,omitempty"`
	Estimate     *WaitEstimate `json:"estimate,omitempty"`
}

type QueueHolder struct {
	ID             string `json:"job-id"`
	TaskID         string `json:"task-id,omitempty"`
	Pool           string `json:"pool"`
	Workspace      bool   `json:"workspace-conflict"`
	CleanupPending bool   `json:"cleanup-pending"`
}

type WaitEstimate struct {
	Status      string `json:"status"`
	Reason      string `json:"reason,omitempty"`
	Samples     int    `json:"samples"`
	RemainingMS *int64 `json:"remaining-ms"`
}
