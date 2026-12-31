package config

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
	"resourcebroker/internal/disk"
)

// Leave a minute for the confirm response and coordinator bookkeeping.
const ConfirmTimeout = 30 * time.Minute
const MaxPrepare = ConfirmTimeout - time.Minute

const DefaultPool = "compute"
const MaxProviders = 32
const filename = "broker.toml"

type Admission struct {
	DiskMinimum *disk.Threshold `toml:"disk-minimum,omitempty" json:"disk-minimum,omitempty"`
	DiskBytes   *int64          `toml:"disk-minimum-bytes,omitempty" json:"disk-minimum-bytes,omitempty"`
	Policy      string          `toml:"policy" json:"policy"`
	QueueLimit  int             `toml:"queue-limit" json:"queue-limit"`
}

func (a Admission) Threshold() disk.Threshold {
	if a.DiskBytes != nil {
		return disk.Threshold{Bytes: *a.DiskBytes}
	}
	return *a.DiskMinimum
}

type Pool struct {
	Capacity int `toml:"capacity" json:"capacity"`
}
type Workload struct {
	Pool string `toml:"pool" json:"pool"`
}
type Timeouts struct {
	Execution    string `toml:"execution" json:"execution"`
	MaxExecution string `toml:"max-execution" json:"max-execution"`
}
type Artifacts struct {
	Retention  string `toml:"retention" json:"retention"`
	QuotaBytes int64  `toml:"quota-bytes" json:"quota-bytes"`
}
type Logs struct {
	Retention string `toml:"retention" json:"retention"`
}
type Leases struct {
	TTL     string `toml:"ttl" json:"ttl"`
	Offer   string `toml:"offer" json:"offer"`
	Prepare string `toml:"prepare" json:"prepare"`
}

func validTags(tags []string) bool {
	if len(tags) > 32 {
		return false
	}
	for _, tag := range tags {
		if strings.TrimSpace(tag) == "" || len(tag) > 128 || strings.ContainsAny(tag, "\x00\r\n") {
			return false
		}
	}
	return true
}

type Provider struct {
	HourlyList   bool                `toml:"hourly-list,omitempty"`
	Tags         []string            `toml:"tags,omitempty"`
	ResourceTags map[string][]string `toml:"resource-tags,omitempty"`
	Command      string              `toml:"command"`
	Args         []string            `toml:"args,omitempty"`
}
type Telemetry struct {
	Memory bool `toml:"memory" json:"memory"`
}
type PressureGuard struct {
	Enabled  bool   `toml:"enabled" json:"enabled"`
	Enter    string `toml:"enter" json:"enter"`
	Resume   string `toml:"resume" json:"resume"`
	Fallback string `toml:"fallback" json:"fallback"`
	High     int64  `toml:"swap-high-bytes-per-second" json:"swap-high-bytes-per-second"`
	Low      int64  `toml:"swap-low-bytes-per-second" json:"swap-low-bytes-per-second"`
}

type Profile struct {
	Guard     *PressureGuard      `toml:"pressure-guard,omitempty" json:"pressure-guard,omitempty"`
	Telemetry Telemetry           `toml:"telemetry" json:"telemetry"`
	Admission Admission           `toml:"admission" json:"admission"`
	Pools     map[string]Pool     `toml:"pools" json:"pools"`
	Workloads map[string]Workload `toml:"workloads" json:"workloads"`
	Timeouts  Timeouts            `toml:"timeouts" json:"timeouts"`
	Artifacts Artifacts           `toml:"artifacts" json:"artifacts"`
	Logs      Logs                `toml:"logs" json:"logs"`
	Leases    Leases              `toml:"leases" json:"leases"`
	Providers map[string]Provider `toml:"providers,omitempty" json:"-"`
	Version   string              `toml:"-" json:"version"`
}

func defaults() Profile {
	return Profile{
		Telemetry: Telemetry{Memory: true},
		Admission: Admission{Policy: "concurrency", QueueLimit: 64},
		Timeouts:  Timeouts{MaxExecution: "60m"},
		Artifacts: Artifacts{Retention: "24h", QuotaBytes: 10 << 30},
		Logs:      Logs{Retention: "24h"},
		Leases:    Leases{TTL: "10m", Offer: "30s", Prepare: "3m"},
	}
}

func Load(dir string) error { _, err := Read(dir); return err }

func readSource(dir string) ([]byte, string, error) {
	data, err := os.ReadFile(filepath.Join(dir, filename))
	if errors.Is(err, os.ErrNotExist) {
		return nil, "default", nil
	}
	return data, fmt.Sprintf("%x", sha256.Sum256(data)), err
}

func Read(dir string) (Profile, error) {
	data, version, err := readSource(dir)
	if err != nil {
		return defaults(), err
	}
	return parse(data, version)
}

func parse(data []byte, version string) (Profile, error) {
	c := defaults()
	if version == "default" {
		c.Pools = map[string]Pool{DefaultPool: {Capacity: 1}}
		c.Workloads = map[string]Workload{"build": {Pool: DefaultPool}}
	} else {
		err := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&c)
		var missing *toml.StrictMissingError
		if errors.As(err, &missing) {
			return c, errors.New(missing.String())
		}
		if err != nil {
			return c, err
		}
	}
	if c.Timeouts.Execution == "" {
		c.Timeouts.Execution = c.Timeouts.MaxExecution
	}
	if c.Admission.DiskMinimum == nil && c.Admission.DiskBytes == nil {
		c.Admission.DiskMinimum = &disk.Threshold{BasisPoints: 500}
	}
	c.Version = version
	return c, c.Validate()
}

var name = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`)

func (c Profile) Validate() error {
	if g := c.Guard; g != nil && g.Enabled {
		enter, resume, fallback := Duration(g.Enter), Duration(g.Resume), Duration(g.Fallback)
		if enter%time.Millisecond != 0 || resume%time.Millisecond != 0 || fallback%time.Millisecond != 0 ||
			enter < 5*time.Second || resume <= enter || fallback < 10*time.Second ||
			resume > time.Hour || fallback > time.Hour || g.Low <= 0 || g.High <= g.Low {
			return errors.New("pressure-guard: require whole milliseconds, 5s <= enter < resume <= 1h, 10s <= fallback <= 1h and 0 < swap-low-bytes-per-second < swap-high-bytes-per-second")
		}
	}
	if c.Admission.Policy != "concurrency" {
		return errors.New("admission.policy: expected concurrency")
	}
	if (c.Admission.DiskMinimum == nil) == (c.Admission.DiskBytes == nil) {
		return errors.New("admission: specify either disk-minimum or disk-minimum-bytes")
	}
	if t := c.Admission.DiskMinimum; t != nil && !t.Valid() {
		return errors.New("admission.disk-minimum: expected a percentage or GB")
	}
	if c.Admission.DiskBytes != nil && *c.Admission.DiskBytes < disk.Reserve {
		return errors.New("admission.disk-minimum-bytes: expected at least 16777216")
	}
	if c.Admission.QueueLimit < 1 || c.Admission.QueueLimit > 256 {
		return errors.New("admission.queue-limit: expected 1..256")
	}
	if len(c.Pools) == 0 || len(c.Pools) > 64 || len(c.Workloads) == 0 || len(c.Workloads) > 128 {
		return errors.New("expected 1..64 pools and 1..128 workloads")
	}
	for k, p := range c.Pools {
		if !name.MatchString(k) || p.Capacity < 1 || p.Capacity > 256 {
			return fmt.Errorf("pools.%s.capacity: invalid pool name or capacity outside 1..256", k)
		}
	}
	for k, w := range c.Workloads {
		if !name.MatchString(k) || c.Pools[w.Pool].Capacity == 0 {
			return fmt.Errorf("workloads.%s.pool: invalid class or unknown pool", k)
		}
	}
	if len(c.Providers) > MaxProviders {
		return errors.New("too many providers")
	}
	for k, p := range c.Providers {
		if !validTags(p.Tags) || len(p.ResourceTags) > 256 {
			return fmt.Errorf("providers.%s: invalid resource labels", k)
		}
		for id, tags := range p.ResourceTags {
			if id == "" || len(id) > 256 || !validTags(tags) {
				return fmt.Errorf("providers.%s: invalid resource entry", k)
			}
		}
		if !name.MatchString(k) || p.Command == "" {
			return fmt.Errorf("providers.%s.command: invalid provider", k)
		}
	}
	for field, value := range map[string]string{
		"timeouts.execution": c.Timeouts.Execution, "timeouts.max-execution": c.Timeouts.MaxExecution,
		"artifacts.retention": c.Artifacts.Retention, "logs.retention": c.Logs.Retention,
		"leases.ttl": c.Leases.TTL, "leases.offer": c.Leases.Offer, "leases.prepare": c.Leases.Prepare,
	} {
		if Duration(value) < time.Millisecond {
			return fmt.Errorf("%s: expected duration >= 1ms", field)
		}
	}
	if Duration(c.Leases.Prepare) > MaxPrepare {
		return fmt.Errorf("leases.prepare: maximum %s", MaxPrepare)
	}
	if _, err := c.Execution(""); err != nil {
		return err
	}
	if c.Artifacts.QuotaBytes < 1 {
		return errors.New("artifacts.quota-bytes: expected positive quota")
	}
	return nil
}

// Duration is for values already validated by Read or Validate.
func Duration(s string) time.Duration { d, _ := time.ParseDuration(s); return d }

func (c Profile) Execution(s string) (time.Duration, error) {
	if s == "" {
		s = c.Timeouts.Execution
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 || d > Duration(c.Timeouts.MaxExecution) {
		return 0, fmt.Errorf("execution timeout must be positive and at most %s", c.Timeouts.MaxExecution)
	}
	return d, nil
}

var ErrStale = errors.New("configuration changed on disk; reload before applying")

// Replace writes a complete, validated profile on the same volume. Only the
// coordinator calls it, with a copy retaining all non-editable provider fields.
func Replace(dir string, c Profile) (Profile, error) {
	if err := c.Validate(); err != nil {
		return c, err
	}
	b, err := toml.Marshal(c)
	if err != nil {
		return c, err
	}
	tmp, err := writePrivate(dir, ".profile-*", b)
	if err != nil {
		return c, err
	}
	defer os.Remove(tmp)
	_, version, err := readSource(dir)
	if err != nil {
		return c, err
	}
	if version != c.Version {
		return c, ErrStale
	}
	if err = os.Rename(tmp, filepath.Join(dir, filename)); err != nil {
		return c, err
	}
	c.Version = fmt.Sprintf("%x", sha256.Sum256(b))
	return c, nil
}

func writePrivate(dir, pattern string, data []byte) (string, error) {
	tmp, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if e := tmp.Close(); err == nil {
		err = e
	}
	if err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	return tmp.Name(), nil
}
