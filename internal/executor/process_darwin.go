package executor

/*
#include <libproc.h>
#include <sys/proc_info.h>
#include <sys/resource.h>
#include <errno.h>
#include <unistd.h>

static int64_t current_rss(void) {
 struct proc_taskinfo task = {0};
 if (proc_pidinfo(getpid(), PROC_PIDTASKINFO, 0, &task, sizeof(task)) != sizeof(task)) return 0;
 return task.pti_resident_size;
}

static int inspect_process(int pid, uint64_t *start, int *group, int *parent) {
 struct proc_bsdinfo info = {0};
 int size = proc_pidinfo(pid, PROC_PIDTBSDINFO, 0, &info, sizeof(info));
 if (size != sizeof(info)) return errno ? errno : EIO;
 *start = info.pbi_start_tvsec * 1000000ULL + info.pbi_start_tvusec;
 *group = info.pbi_pgid;
 *parent = info.pbi_ppid;
 return 0;
}

static int64_t footprint(int pid) {
 struct rusage_info_v0 usage = {0};
 if (proc_pid_rusage(pid, RUSAGE_INFO_V0, (rusage_info_t *)&usage) != 0) return -1;
 return usage.ri_phys_footprint;
}

static int list_pids(uint32_t kind, int leader, int *ids, int count) {
 int n = proc_listpids(kind, leader, ids, count * sizeof(int));
 if (n < 0 || n % sizeof(int) != 0) return -1;
 return n / sizeof(int);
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
	p, err := inspectMember(pid)
	return p.ProcessIdentity, err
}

func inspectMember(pid int) (member, error) {
	var start C.uint64_t
	var group, parent C.int
	if code := C.inspect_process(C.int(pid), &start, &group, &parent); code != 0 {
		return member{}, syscall.Errno(code)
	}
	return member{job.ProcessIdentity{PID: pid, PGID: int(group), StartUS: int64(start)}, int(parent)}, nil
}

func footprint(pid int) int64 { return int64(C.footprint(C.int(pid))) }

// Bound both work and memory. A full buffer may mean a truncated list.
func candidates(leader job.ProcessIdentity) (map[int]member, bool) {
	var ids [1025]C.int
	members := make(map[int]member)
	for _, kind := range []C.uint32_t{C.PROC_PGRP_ONLY, C.PROC_PPID_ONLY} {
		n := int(C.list_pids(kind, C.int(leader.PID), &ids[0], C.int(len(ids))))
		if n < 0 || n >= len(ids) {
			return nil, false
		}
		for _, id := range ids[:n] {
			pid := int(id)
			if _, seen := members[pid]; seen {
				continue
			}
			m, err := inspectMember(pid)
			if err != nil || m.StartUS < leader.StartUS || (m.PGID != leader.PGID && m.parent != leader.PID) {
				return nil, false
			}
			members[pid] = m
		}
	}
	return members, members[leader.PID].ProcessIdentity == leader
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
