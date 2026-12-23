package providers

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"resourcebroker/internal/config"
)

func TestParkAndReconnect(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip(err)
	}
	script, err := filepath.Abs("../../examples/providers/phone.py")
	if err != nil {
		t.Fatal(err)
	}
	c := New(t.TempDir(), "phone", config.Provider{Command: "python3", Args: []string{script}})
	defer c.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	before := time.Now()
	items, err := c.List(ctx)
	if err != nil || len(items) != 1 {
		t.Fatal(err, items)
	}
	c.Park(before)
	if c.cmd == nil {
		t.Fatal("closed recently used driver")
	}
	c.Park(time.Now())
	if c.cmd != nil {
		t.Fatal("idle provider still alive")
	}
	next, err := c.List(ctx)
	if err != nil || len(next) != 1 || next[0].Instance != items[0].Instance {
		t.Fatal(err, next)
	}
}
