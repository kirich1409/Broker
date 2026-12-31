package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"

	"resourcebroker/internal/artifacts"
	"resourcebroker/internal/config"
	"resourcebroker/internal/disk"
	"resourcebroker/internal/executor"
	"resourcebroker/internal/job"
	"resourcebroker/internal/leases"
)

const maxRequest = 256 << 10

type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type Reply struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

type ErrorData struct {
	Volume       string `json:"volume,omitempty"`
	Available    *int64 `json:"available-bytes,omitempty"`
	Minimum      int64  `json:"minimum-bytes,omitempty"`
	Reason       string `json:"reason"`
	Retryable    bool   `json:"retryable"`
	RetryAfterMS int    `json:"retry-after-ms,omitempty"`
}

type RPCError struct {
	Code    int       `json:"code"`
	Message string    `json:"message"`
	Data    ErrorData `json:"data"`
}

func (e *RPCError) Error() string { return fmt.Sprintf("%s: %s", e.Data.Reason, e.Message) }

func fault(code int, reason, message string) *RPCError {
	return &RPCError{Code: code, Message: message, Data: ErrorData{Reason: reason}}
}

func recovering() *RPCError {
	e := fault(-32004, "recovering", "broker startup in progress")
	e.Data.Retryable = true
	e.Data.RetryAfterMS = 100
	return e
}

func failure(err error) *RPCError {
	switch {
	case errors.Is(err, config.ErrStale):
		return fault(-32011, "config_conflict", err.Error())
	case errors.Is(err, artifacts.ErrQuota):
		return fault(-32012, "artifact_quota_exceeded", "quota below published or reserved size")
	case errors.Is(err, job.ErrInvalid):
		return fault(-32602, "invalid_params", err.Error())
	case errors.Is(err, artifacts.ErrSpace):
		e := fault(-32013, "disk_reserve", "insufficient disk space for safe execution")
		var reserve *disk.QueueReserveError
		if errors.As(err, &reserve) {
			e.Message = "cannot safely queue request, retry with the same request-id"
			e.Data.Volume = "state"
			e.Data.Available = &reserve.Available
			e.Data.Minimum = disk.Reserve
		}
		e.Data.Retryable = true
		e.Data.RetryAfterMS = 5000
		return e
	case errors.Is(err, job.ErrQueueFull):
		e := fault(-32006, "queue_full", err.Error())
		e.Data.Retryable = true
		e.Data.RetryAfterMS = 500
		return e
	case errors.Is(err, job.ErrExpired):
		return fault(-32007, "artifact_expired", err.Error())
	case errors.Is(err, job.ErrLease):
		return fault(-32008, "lease_inactive", err.Error())
	case errors.Is(err, job.ErrUnavailable):
		return fault(-32009, "resource_unavailable", err.Error())
	case errors.Is(err, job.ErrBusy):
		e := fault(-32001, "busy", err.Error())
		e.Data.Retryable = true
		e.Data.RetryAfterMS = 500
		return e
	case errors.Is(err, job.ErrConflict):
		return fault(-32002, "request_conflict", err.Error())
	case errors.Is(err, job.ErrNotFound):
		return fault(-32003, "job_not_found", err.Error())
	default:
		log.Printf("storage: %v", err)
		return fault(-32005, "storage_unavailable", job.ErrStorage.Error())
	}
}

type AcquireID struct {
	ID string `json:"acquire-id"`
}
type TokenParams struct {
	LeaseID string `json:"lease-id"`
}
type RenewParams struct {
	LeaseID   string `json:"lease-id"`
	RequestID string `json:"request-id"`
}
type RegisterParams struct {
	Provider string `json:"provider"`
	Address  string `json:"address"`
}

type StatusParams struct {
	AcquireID string `json:"acquire-id,omitempty"`
	ID        string `json:"job-id,omitempty"`
}

type WaitParams struct {
	AcquireID string `json:"acquire-id,omitempty"`
	ID        string `json:"job-id,omitempty"`
	TimeoutMS int    `json:"timeout-ms"`
}
type ArtifactParams struct {
	ID          string `json:"artifact-id"`
	Destination string `json:"destination"`
}

type LogParams struct {
	ID     string `json:"job-id,omitempty"`
	Stream string `json:"stream"`
	Offset int64  `json:"offset"`
	Limit  int    `json:"limit"`
}

type ServiceStatus struct {
	PID     int    `json:"pid,omitempty"`
	Version string `json:"version,omitempty"`
	Commit  string `json:"commit,omitempty"`
	Schema  int    `json:"schema"`
	Jobs    int    `json:"jobs"`
	Leases  int    `json:"leases"`
}

type DoctorResult struct {
	PID       int                   `json:"pid"`
	Version   string                `json:"version"`
	Commit    string                `json:"commit"`
	Schema    int                   `json:"schema"`
	Current   bool                  `json:"current"`
	Providers leases.ProviderHealth `json:"providers"`
}

func hello(ready bool) map[string]any {
	return map[string]any{
		"version":           1,
		"ready":             ready,
		"methods":           []string{"v1.hello", "v1.submit", "v1.status", "v1.wait", "v1.cancel", "v1.logs", "v1.artifact", "v1.capabilities", "v1.vm", "v1.register-existing", "v1.acquire", "v1.confirm", "v1.access", "v1.renew", "v1.release", "v1.overview", "v1.jobs", "v1.metrics", "v1.leases", "v1.lease-events", "v1.watch", "v1.settings", "v1.apply", "v1.service-status", "v1.shutdown", "v1.doctor"},
		"max-request-bytes": maxRequest,
		"max-log-bytes":     executor.MaxLogChunk,
	}
}

func decode(raw []byte, target any) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(target) == nil && d.Decode(new(any)) == io.EOF
}

type WatchParams struct {
	After int64 `json:"after"`
}
