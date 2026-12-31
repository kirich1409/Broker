package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestProfile(t *testing.T) {
	dir := t.TempDir()
	if err := Load(dir); err != nil {
		t.Fatal(err)
	}
	profile := `[admission]
policy = "concurrency"
[pools.compute]
capacity = 1
[workloads.build]
pool = "compute"
`
	for _, extra := range []string{"", "typo = true", "[workloads.extra]\npool = \"compute\""} {
		if err := os.WriteFile(filepath.Join(dir, "broker.toml"), []byte(profile+extra), 0600); err != nil {
			t.Fatal(err)
		}
		err := Load(dir)
		if (extra != "typo = true") != (err == nil) {
			t.Fatalf("extra %q: %v", extra, err)
		}
	}
}

func TestPrepareBoundary(t *testing.T) {
	dir := t.TempDir()
	base, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"29m", "29m1ms"} {
		leases := base.Leases
		leases.Prepare = value
		valid := value == "29m"
		_, err := (Patch{Version: base.Version, Leases: &leases}).Apply(base)
		if (err == nil) != valid {
			t.Fatalf("patch %s: %v", value, err)
		}
		profile := "[pools.compute]\ncapacity=1\n[workloads.build]\npool='compute'\n[leases]\nprepare='" + value + "'\n"
		if err := os.WriteFile(filepath.Join(dir, "broker.toml"), []byte(profile), 0600); err != nil {
			t.Fatal(err)
		}
		if err := Load(dir); (err == nil) != valid {
			t.Fatalf("TOML %s: %v", value, err)
		}
	}
}

func TestTelemetrySurvivesSettings(t *testing.T) {
	dir := t.TempDir()
	for _, explicit := range []bool{false, true} {
		data := "[pools.compute]\ncapacity=1\n[workloads.build]\npool='compute'\n"
		if explicit {
			data += "[telemetry]\nmemory=false\n"
		}
		if err := os.WriteFile(filepath.Join(dir, "broker.toml"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Read(dir)
		if err != nil || cfg.Telemetry.Memory == explicit {
			t.Fatal(cfg, err)
		}
		next, err := (Patch{Version: cfg.Version, Pools: map[string]Pool{"compute": {Capacity: 2}}}).Apply(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = Replace(dir, next); err != nil {
			t.Fatal(err)
		}
		got, err := Read(dir)
		if err != nil || got.Telemetry.Memory == explicit || got.Pools["compute"].Capacity != 2 {
			t.Fatal(got, err)
		}
	}
}

func TestGuardSettings(t *testing.T) {
	dir := t.TempDir()
	c, err := Read(dir)
	if err != nil || c.Guard != nil {
		t.Fatal(c.Guard, err)
	}
	valid := PressureGuard{Enabled: true, Enter: "5s", Resume: "6s", Fallback: "10s", High: 100, Low: 1}
	for _, mutate := range []func(*PressureGuard){
		func(g *PressureGuard) { g.Enter = "4.999s" }, func(g *PressureGuard) { g.Resume = g.Enter }, func(g *PressureGuard) { g.Resume = "1h1s" }, func(g *PressureGuard) { g.Fallback = "9s" }, func(g *PressureGuard) { g.Fallback = "" }, func(g *PressureGuard) { g.High = g.Low }, func(g *PressureGuard) { g.Low = 0 }, func(g *PressureGuard) { g.Enter = "5.00000001s" },
	} {
		g := valid
		mutate(&g)
		c.Guard = &g
		if c.Validate() == nil {
			t.Fatal("accepted", g)
		}
	}
	for _, enabled := range []bool{false, true} {
		valid.Enabled = enabled
		c.Guard = &valid
		next, err := (Patch{Version: c.Version}).Apply(c)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = Replace(dir, next); err != nil {
			t.Fatal(err)
		}
		c, err = Read(dir)
		if err != nil || c.Guard == nil || *c.Guard != valid {
			t.Fatal(c.Guard, err)
		}
	}
}

func TestDiskMinimum(t *testing.T) {
	c, err := Read(t.TempDir())
	if err != nil || c.Admission.Threshold().BasisPoints != 500 {
		t.Fatal(c.Admission, err)
	}
	c.Admission.DiskMinimum = nil
	n := int64(16 << 20)
	c.Admission.DiskBytes = &n
	if err = c.Validate(); err != nil {
		t.Fatal(err)
	}
	n--
	if c.Validate() == nil {
		t.Fatal("minimum below SQLite reserve")
	}
}

func TestDiskUnits(t *testing.T) {
	const suffix = "\n[pools.compute]\ncapacity=1\n[workloads.build]\npool='compute'\n"
	for _, setting := range []string{"disk-minimum={}", "disk-minimum='0%'", "disk-minimum='100%'", "disk-minimum='-1GB'", "disk-minimum='0.01GB'", "disk-minimum='1.444%'", "disk-minimum='9223372037GB'", "disk-minimum='5%'\ndisk-minimum-bytes=67108864", "disk-minimum=5", "disk-minimum-bytes=0"} {
		if _, err := parse([]byte("[admission]\n"+setting+suffix), "test"); err == nil {
			t.Errorf("accepted %s", setting)
		}
	}
	for _, setting := range []string{"disk-minimum='5%'", "disk-minimum='2.75 GB'", "disk-minimum-bytes=67108864"} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "broker.toml"), []byte("[admission]\n"+setting+suffix), 0600); err != nil {
			t.Fatal(err)
		}
		c, err := Read(dir)
		if err != nil {
			t.Fatal(setting, err)
		}
		if _, err = Replace(dir, c); err != nil {
			t.Fatal(err)
		}
		next, err := Read(dir)
		if err != nil || next.Admission.Threshold() != c.Admission.Threshold() {
			t.Fatal(setting, err, next.Admission)
		}
		var patch Patch
		if err = json.Unmarshal([]byte(`{"disk-minimum":"12.5GB"}`), &patch); err != nil {
			t.Fatal(err)
		}
		patch.Version = next.Version
		updated, err := patch.Apply(next)
		if err != nil || updated.Admission.DiskBytes != nil || updated.Admission.Threshold().Bytes != 12_500_000_000 {
			t.Fatal(updated.Admission, err)
		}
	}
}
