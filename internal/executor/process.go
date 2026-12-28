package executor

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"resourcebroker/internal/job"
)

// Gate runs only in the short-lived child. EOF before permission means
// the coordinator died without committing the process identity.
func Gate(argv []string) int {
	permit := os.NewFile(3, "permit")
	failure := os.NewFile(4, "exec-error")
	syscall.CloseOnExec(4)
	var b [1]byte
	_, err := io.ReadFull(permit, b[:])
	permit.Close()
	if err != nil || b[0] != 1 || len(argv) == 0 {
		return 125
	}
	path, err := exec.LookPath(argv[0])
	if err == nil {
		err = syscall.Exec(path, argv, os.Environ())
	}
	failure.Write([]byte{1})
	return 125
}

type Result struct {
	State      job.State
	Outcome    job.Outcome
	CleanupErr error
}

func (r *Result) fail(reason string) {
	r.State = job.Failed
	r.Outcome.Reason = &reason
}

func Run(dir, id string, req job.SubmitRequest, record func(job.ProcessIdentity) error) (result Result) {

	return RunContext(context.Background(), time.Hour, dir, id, req, true, record)
}

func RunContext(parent context.Context, timeout time.Duration, dir, id string, req job.SubmitRequest, memory bool, record func(job.ProcessIdentity) error) (result Result) {
	result.fail("output_unavailable")
	logs := filepath.Join(dir, "jobs", id)
	if err := os.MkdirAll(logs, 0700); err != nil {
		return
	}
	var writers [2]logWriter
	for i, name := range []string{"stdout", "stderr"} {
		f, err := os.OpenFile(filepath.Join(logs, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return
		}
		writers[i].f = f
		defer func() {
			if f.Close() != nil {
				result.fail("output_incomplete")
			}
		}()
	}
	result.fail("spawn_failed")
	binary, err := os.Executable()
	if err != nil {
		return
	}
	read, write, err := os.Pipe()
	if err != nil {
		return
	}
	defer read.Close()
	defer write.Close()
	execStatus, notify, err := os.Pipe()
	if err != nil {
		return
	}
	defer notify.Close()
	defer execStatus.Close()
	cmd := exec.Command(binary, append([]string{"_exec"}, req.Argv...)...)
	cmd.Dir = req.CWD
	cmd.Env = cmd.Environ()
	for k, v := range req.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.ExtraFiles = []*os.File{read, notify}
	cmd.Stdout = &writers[0]
	cmd.Stderr = &writers[1]
	cmd.WaitDelay = time.Second
	if err = cmd.Start(); err != nil {
		return
	}
	read.Close()
	notify.Close()
	identity, err := inspect(cmd.Process.Pid)
	if err != nil || identity.PGID != cmd.Process.Pid || record(identity) != nil {
		write.Close()
		cmd.Wait()
		result.fail("identity_unavailable")
		return
	}

	if parent.Err() != nil {
		write.Close()
		cmd.Wait()
		result.fail("cancelled")
		result.State = job.Cancelled
		return
	}
	started := time.Now()
	ctx, done := context.WithTimeout(parent, timeout)
	defer done()
	killed := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(killed)
		// No group signal by bare PID. The exec gate retains the process identity.
		current, e := inspect(identity.PID)
		if e == nil && current == identity {
			syscall.Kill(-identity.PGID, syscall.SIGKILL)
		} else {
			// os.Process only refers to this still-unreaped child.
			cmd.Process.Kill()
		}
	})
	_, permitErr := write.Write([]byte{1})
	write.Close()
	var marker [1]byte
	_, execErr := execStatus.Read(marker[:])
	// The close-on-exec pipe keeps the gate's footprint out of the samples.
	var finishMemory func() *job.GroupMemory
	if memory && permitErr == nil && execErr == io.EOF {
		finishMemory = monitorMemory(identity)
	}
	waitErr := cmd.Wait()
	if !stop() {
		<-killed
		defer func() {
			if ctx.Err() == context.DeadlineExceeded {
				result.fail("execution_timeout")
				result.State = job.TimedOut
			} else {
				result.fail("cancelled")
				result.State = job.Cancelled
			}
		}()
	}
	elapsed := time.Since(started).Milliseconds()
	if finishMemory != nil {
		result.Outcome.GroupMemory = finishMemory()
	}
	result.CleanupErr = waitGone(identity.PGID)
	if permitErr != nil || execErr != io.EOF || cmd.ProcessState == nil {
		return
	}
	o := &result.Outcome
	o.DurationMS = &elapsed
	o.StdoutTruncated = writers[0].truncated
	o.StderrTruncated = writers[1].truncated
	if usage, ok := cmd.ProcessState.SysUsage().(*syscall.Rusage); ok && usage.Maxrss > 0 {
		rss := int64(usage.Maxrss)
		o.PeakRSS = &rss
	}
	status := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if status.Signaled() {
		signal := int(status.Signal())
		o.Signal = &signal
		result.fail("signal")
	} else {
		code := cmd.ProcessState.ExitCode()
		o.ExitCode = &code
		if code == 0 {
			result.State = job.Succeeded
			o.Reason = nil
		} else {
			result.fail("nonzero_exit")
		}
	}
	if writers[0].err != nil || writers[1].err != nil || waitErr == exec.ErrWaitDelay {
		result.fail("output_incomplete")
	}
	return
}
