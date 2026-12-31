package config

import "resourcebroker/internal/disk"

// Patch deliberately has no fields for provider commands, paths or arbitrary
// environment. Supplied sections replace their entire map/struct.
type Patch struct {
	DiskMinimum *disk.Threshold     `json:"disk-minimum,omitempty"`
	Version     string              `json:"version"`
	Preview     bool                `json:"preview,omitempty"`
	Pools       map[string]Pool     `json:"pools"`
	Workloads   map[string]Workload `json:"workloads"`
	Timeouts    *Timeouts           `json:"timeouts,omitempty"`
	Logs        *Logs               `json:"logs,omitempty"`
	Artifacts   *Artifacts          `json:"artifacts,omitempty"`
	Leases      *Leases             `json:"leases,omitempty"`
}

func (p Patch) Apply(c Profile) (Profile, error) {
	if p.Version == "" || p.Version != c.Version {
		return c, ErrStale
	}
	if p.DiskMinimum != nil {
		c.Admission.DiskMinimum = p.DiskMinimum
		c.Admission.DiskBytes = nil
	}
	if p.Pools != nil {
		c.Pools = p.Pools
	}
	if p.Workloads != nil {
		c.Workloads = p.Workloads
	}
	if p.Timeouts != nil {
		c.Timeouts = *p.Timeouts
	}
	if p.Logs != nil {
		c.Logs = *p.Logs
	}
	if p.Artifacts != nil {
		c.Artifacts = *p.Artifacts
	}
	if p.Leases != nil {
		c.Leases = *p.Leases
	}
	return c, c.Validate()
}

func Unchanged(dir, version string) bool {
	_, v, err := readSource(dir)
	return err == nil && v == version
}
