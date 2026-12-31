package leases

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"resourcebroker/internal/disk"
	"resourcebroker/internal/host"
	"resourcebroker/internal/job"
	"resourcebroker/internal/memorybudget"
	"resourcebroker/internal/providers"
)

type Need struct {
	Type     string   `json:"type"`
	Provider string   `json:"provider,omitempty"`
	Tags     []string `json:"tags,omitempty"`
	Count    int      `json:"count,omitempty"`
}

type Request struct {
	RequestID string `json:"request-id"`
	TaskID    string `json:"task-id,omitempty"`
	Needs     []Need `json:"needs"`
}

func validKey(key string) bool {
	return len(key) > 0 && len(key) <= 128 && !strings.ContainsAny(key, "\x00\r\n")
}
func (r *Request) normalize() ([]byte, error) {
	if !validKey(r.RequestID) || (r.TaskID != "" && !validKey(r.TaskID)) || len(r.Needs) == 0 {
		return nil, job.ErrInvalid
	}
	total := 0
	for i := range r.Needs {
		n := &r.Needs[i]
		if n.Count == 0 {
			n.Count = 1
		}
		if n.Count < 1 || n.Count > 16 || !validKey(n.Type) || len(n.Provider) > 64 || len(n.Tags) > 32 {
			return nil, job.ErrInvalid
		}
		for _, tag := range n.Tags {
			if !validKey(tag) {
				return nil, job.ErrInvalid
			}
		}
		total += n.Count
		slices.Sort(n.Tags)
		n.Tags = slices.Compact(n.Tags)
	}
	if total > 16 {
		return nil, fmt.Errorf("%w: up to 16 resources per lease", job.ErrInvalid)
	}
	b, _ := json.Marshal(r)
	h := sha256.Sum256(b)
	return h[:], nil
}

type Status struct {
	Disk      *disk.Wait      `json:"disk-wait,omitempty"`
	Guard     *host.GuardView `json:"pressure-guard,omitempty"`
	ID        string          `json:"acquire-id"`
	TaskID    string          `json:"task-id,omitempty"`
	State     string          `json:"state"`
	Reason    string          `json:"reason,omitempty"`
	Accepted  int64           `json:"accepted-at-ms"`
	ConfirmBy int64           `json:"confirm-by,omitempty"`
	ExpiresAt int64           `json:"expires-at,omitempty"`
	InUse     bool            `json:"in-use,omitempty"`
}

type Target struct {
	Provider   string            `json:"provider"`
	ID         string            `json:"id"`
	Type       string            `json:"type"`
	Connection map[string]string `json:"connection"`
}
type Grant struct {
	Status
	LeaseID string   `json:"lease-id,omitempty"`
	Targets []Target `json:"targets,omitempty"`
}

type Key struct {
	Provider string `json:"provider"`
	ID       string `json:"id"`
}
type Assignment struct {
	Memory       *providers.Memory `json:"-"`
	Variant      []string          `json:"variant,omitempty"`
	RequiredTags []string          `json:"required-tags,omitempty"`
	Key
	Instance   string            `json:"instance"`
	Type       string            `json:"type"`
	Generation string            `json:"generation"`
	Cold       bool              `json:"cold,omitempty"`
	Connection map[string]string `json:"-"`
}

func (a Assignment) operation(action string) providers.Operation {
	op := providers.Operation{ID: a.ID, Generation: a.Generation, Instance: a.Instance, OperationID: action + "-" + a.Generation}
	if action == "prepare" {
		op.Variant = a.Variant
	}
	return op
}

// Only the verification hash is persisted. Reconciliation fetches connection
// details again from an authenticated local driver.
type Record struct {
	Status
	Request Request       `json:"request"`
	Digest  []byte        `json:"digest"`
	Hash    []byte        `json:"hash,omitempty"`
	Held    []Assignment  `json:"held,omitempty"`
	Jobs    []string      `json:"jobs,omitempty"`
	TTL     time.Duration `json:"ttl"`
}

type Repository interface {
	ObserveLease(id, phase string, a Assignment) error
	ObserveCatalog(provider string, items []providers.Resource) error
	SaveLease(Record) error
	BeginLease(Record, time.Time) (memorybudget.Decision, error)
	Status(string) (job.Job, error)
	LeaseByID(string) (Record, error)
	LeaseByRequest(string) (Record, error)
	PendingLeases() ([]Record, error)
	RenewLease(Record, string) (int64, error)
}

type Capacity struct {
	Variants [][]string          `json:"variants,omitempty"`
	Choices  map[string][]string `json:"choices,omitempty"`
	Provider string              `json:"provider"`
	Online   bool                `json:"online"`
	Type     string              `json:"type,omitempty"`
	Tags     []string            `json:"tags,omitempty"`
	State    string              `json:"state"`
}

type Snapshot struct {
	Resources []Capacity `json:"resources"`
	Requests  []Status   `json:"requests"`
}

type candidate struct {
	Key
	resource providers.Resource
}

// A cold slot can materialize exactly one of its advertised tag sets.
func selectVariant(n Need, c candidate) ([]string, bool) {
	if n.Provider != "" && c.Provider != n.Provider || c.resource.Type != n.Type {
		return nil, false
	}
	// A variant can take one additional tag from its advertised choices.
	fit := func(v []string) ([]string, bool) {
		choice := ""
		for _, tag := range n.Tags {
			if slices.Contains(c.resource.Tags, tag) || slices.Contains(v, tag) {
				continue
			}
			if choice != "" || !slices.ContainsFunc(v, func(key string) bool { return slices.Contains(c.resource.Choices[key], tag) }) {
				return nil, false
			}
			choice = tag
		}
		if choice != "" {
			return append(slices.Clone(v), choice), true
		}
		return v, true
	}
	if len(c.resource.Variants) == 0 {
		return fit(nil)
	}
	for _, v := range c.resource.Variants {
		if selected, ok := fit(v); ok {
			return selected, true
		}
	}
	return nil, false
}

// Augmenting paths find an entire matching even if a generic selector appears
// before a more specific one. No reservation is changed during the search.
func match(needs []Need, available []candidate) []Assignment {
	var slots []Need
	for _, n := range needs {
		for i := 0; i < n.Count; i++ {
			slots = append(slots, n)
		}
	}
	if len(slots) > len(available) {
		return nil
	}
	picked := make([]int, len(slots))
	owners := make([]int, len(available))
	var assign func(int, []bool) bool
	assign = func(i int, seen []bool) bool {
		for j, c := range available {
			if seen[j] {
				continue
			}
			if _, ok := selectVariant(slots[i], c); !ok {
				continue
			}
			seen[j] = true
			if owners[j] == 0 || assign(owners[j]-1, seen) {
				owners[j] = i + 1
				picked[i] = j
				return true
			}
		}
		return false
	}
	for i := range slots {
		if !assign(i, make([]bool, len(available))) {
			return nil
		}
	}
	result := make([]Assignment, len(slots))
	for i, j := range picked {
		c := available[j]
		variant, _ := selectVariant(slots[i], c)
		result[i] = Assignment{Memory: c.resource.Memory, Variant: variant, RequiredTags: slots[i].Tags, Key: c.Key, Type: c.resource.Type, Instance: c.resource.Instance, Generation: job.ID("gen"), Cold: c.resource.State == "cold"}
	}
	return result
}
