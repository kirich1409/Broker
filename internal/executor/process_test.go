package executor

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"resourcebroker/internal/job"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "_exec" {
		os.Exit(Gate(os.Args[2:]))
	}
	if len(os.Args) == 2 && os.Args[1] == "_detached_child" {
		// Keep the process tree independent of system interpreter launchers.
		cmd := exec.Command("/bin/sleep", "2")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Run(); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestGateRefusesLaunchWithoutCommit(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "started")
	called := false
	result := Run(dir, "job_test", job.SubmitRequest{CWD: dir, Argv: []string{"/usr/bin/touch", marker}}, func(p job.ProcessIdentity) error {
		called = true
		return errors.New("commit failed")
	})
	if !called || result.State != job.Failed {
		t.Fatalf("expected failed commit: %+v", result)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("marker after denied launch: %v", err)
	}
}

func TestRecoveryRefusesReusedPID(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "15")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	identity, err := inspect(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	identity.StartUS--
	if err = Recover(identity); err == nil {
		t.Fatal("reused PID was accepted")
	}
	if err = cmd.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatal(err)
	}
}

func TestCappedBinaryOutput(t *testing.T) {
	dir := t.TempDir()
	result := Run(dir, "job_test", job.SubmitRequest{CWD: dir, Argv: []string{"/bin/dd", "if=/dev/zero", "bs=1048576", "count=10"}}, func(job.ProcessIdentity) error { return nil })
	if result.State != job.Succeeded || !result.Outcome.StdoutTruncated {
		t.Fatalf("unexpected result %+v", result)
	}
	finished := int64(1)
	j := job.Job{ID: "job_test", Outcome: result.Outcome, Finished: &finished}
	chunk, err := Read(dir, j, "stdout", logLimit-2, 4)
	if err != nil || !chunk.EOF || !chunk.Truncated || chunk.Next != logLimit || string(chunk.Data) != "\x00\x00" {
		t.Fatalf("unexpected chunk: %+v %v", chunk, err)
	}
}
