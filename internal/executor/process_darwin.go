package executor

/*
#include <libproc.h>
#include <sys/proc_info.h>
#include <errno.h>
#include <unistd.h>

static int64_t current_rss(void) {
 struct proc_taskinfo task = {0};
 if (proc_pidinfo(getpid(), PROC_PIDTASKINFO, 0, &task, sizeof(task)) != sizeof(task)) return 0;
 return task.pti_resident_size;
}

static int inspect_process(int pid, uint64_t *start, int *group) {
 struct proc_bsdinfo info = {0};
 int size = proc_pidinfo(pid, PROC_PIDTBSDINFO, 0, &info, sizeof(info));
 if (size != sizeof(info)) return errno ? errno : EIO;
 *start = info.pbi_start_tvsec * 1000000ULL + info.pbi_start_tvusec;
 *group = info.pbi_pgid;
 return 0;
}
*/
import "C"

import (
	"fmt"
	"syscall"
	"time"

	"resourcebroker/internal/job"
)

func inspect(pid int) (job.ProcessIdentity, error) {
	var start C.uint64_t
	var group C.int
	if code := C.inspect_process(C.int(pid), &start, &group); code != 0 {
		return job.ProcessIdentity{}, syscall.Errno(code)
	}
	return job.ProcessIdentity{PID: pid, PGID: int(group), StartUS: int64(start)}, nil
}

// A group without a verifiable leader is never signalled during recovery.
func Recover(p job.ProcessIdentity) error {
	if p.PID == 0 {
		return nil
	}
	if p.PID <= 1 || p.PGID != p.PID {
		return fmt.Errorf("invalid stored process group")
	}
	if syscall.Kill(-p.PGID, 0) == syscall.ESRCH {
		return nil
	}
	current, err := inspect(p.PID)
	if err != nil || current != p {
		return fmt.Errorf("cannot verify process group %d", p.PGID)
	}
	if err = syscall.Kill(-p.PGID, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
		return err
	}
	return waitGone(p.PGID)
}

func waitGone(group int) error {
	for i := 0; i < 50; i++ {
		if syscall.Kill(-group, 0) == syscall.ESRCH {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return fmt.Errorf("group %d still present", group)
}

func CurrentRSS() int64 { return int64(C.current_rss()) }

func GroupGone(group int) bool { return group > 1 && syscall.Kill(-group, 0) == syscall.ESRCH }
