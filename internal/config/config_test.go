package config

import (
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
