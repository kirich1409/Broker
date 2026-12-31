package job

import (
	"crypto/rand"
	"encoding/hex"
	"errors"

	"resourcebroker/internal/disk"
	"resourcebroker/internal/host"
)

type State string

const (
	Queued      State = "queued"
	Publishing  State = "publishing"
	Cancelled   State = "cancelled"
	TimedOut    State = "timed_out"
	Starting    State = "starting"
	Running     State = "running"
	Succeeded   State = "succeeded"
	Failed      State = "failed"
	Interrupted State = "interrupted"
)

var (
	ErrBusy        = errors.New("too many pending operations")
	ErrQueueFull   = errors.New("queue is full")
	ErrExpired     = errors.New("artifact expired")
	ErrLease       = errors.New("lease not active")
	ErrUnavailable = errors.New("resource unavailable")
	ErrConflict    = errors.New("request-id already used with different parameters")
	ErrNotFound    = errors.New("job not found")
	ErrInvalid     = errors.New("invalid parameters")
	ErrStorage     = errors.New("storage unavailable")
)

func ID(prefix string) string {
	var b [16]byte
	rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}

type Receipt struct {
	ID       string `json:"job-id"`
	State    State  `json:"state"`
	Reason   string `json:"reason,omitempty"`
	Replayed bool   `json:"replayed"`
}

type ProcessIdentity struct {
	PID, PGID int
	StartUS   int64
}

// GroupMemory describes periodic observations of a command's process group.
// The two peaks may come from different rounds. Never add them together.
type GroupMemory struct {
	MaxPressure   *int32 `json:"max-pressure-level,omitempty"`
	PeakFootprint *int64 `json:"peak-footprint-bytes"`
	PeakAt        *int64 `json:"peak-at-ms"`
	Processes     int    `json:"processes-at-peak"`
	Samples       int    `json:"samples"`
	Missed        int    `json:"missed"`
	Quality       string `json:"quality"`
	Shared        string `json:"shared-attribution"`
	Unattributed  *int64 `json:"unattributed-peak-bytes"`
	Excluded      int    `json:"unattributed-processes-at-peak"`
}

type Outcome struct {
	Reason          *string      `json:"reason"`
	ExitCode        *int         `json:"exit-code"`
	Signal          *int         `json:"signal"`
	DurationMS      *int64       `json:"duration-ms"`
	PeakRSS         *int64       `json:"peak-rss-bytes"`
	GroupMemory     *GroupMemory `json:"group-memory,omitempty"`
	StdoutTruncated bool         `json:"stdout-truncated"`
	StderrTruncated bool         `json:"stderr-truncated"`
}

type Artifact struct {
	ID        string `json:"artifact-id"`
	JobID     string `json:"job-id"`
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
	ExpiresAt int64  `json:"expires-at"`
}

type Job struct {
	Disk           *disk.Wait      `json:"disk-wait,omitempty"`
	Guard          *host.GuardView `json:"pressure-guard,omitempty"`
	Queue          *QueueInfo      `json:"queue,omitempty"`
	Shadow         *MemoryShadow   `json:"memory-shadow,omitempty"`
	Sequence       int64           `json:"sequence"`
	Workload       string          `json:"workload"`
	Pool           string          `json:"pool"`
	Tool           string          `json:"tool"`
	Temperature    *string         `json:"temperature"`
	WaitMS         *int64          `json:"wait-ms"`
	Artifacts      []Artifact      `json:"artifacts,omitempty"`
	LogExpiresAt   *int64          `json:"log-expires-at,omitempty"`
	ID             string          `json:"job-id"`
	TaskID         string          `json:"task-id,omitempty"`
	State          State           `json:"state"`
	Accepted       int64           `json:"accepted-at-ms"`
	Started        *int64          `json:"started-at-ms"`
	Finished       *int64          `json:"finished-at-ms"`
	CleanupPending bool            `json:"cleanup-pending"`
	Scope          string          `json:"rss-scope"`
	Outcome
}

type LogChunk struct {
	Data      []byte `json:"data-base64"`
	Next      int64  `json:"next-offset"`
	EOF       bool   `json:"eof"`
	Truncated bool   `json:"truncated"`
}
