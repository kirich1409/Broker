package main

/*
#include <libproc.h>
#include <sys/proc_info.h>
#include <sys/resource.h>
#include <sys/sysctl.h>
#include <unistd.h>

static int64_t identity(int pid, int parent) {
 struct proc_bsdinfo info = {0};
 if (pid<=1 || proc_pidinfo(pid, PROC_PIDTBSDINFO, 0, &info, sizeof(info))!=sizeof(info)
     || info.pbi_ppid!=parent || info.pbi_pgid!=pid) return -1;
 return info.pbi_start_tvsec*1000000LL+info.pbi_start_tvusec;
}

static int64_t measured(int pid, int64_t start) {
 struct rusage_info_v0 usage = {0};
 if (start<=0 || identity(pid,getpid())!=start ||
     proc_pid_rusage(pid, RUSAGE_INFO_V0, (rusage_info_t *)&usage)!=0 ||
     identity(pid,getpid())!=start) return -1;
 return usage.ri_phys_footprint;
}

static int64_t swap_used(void) {
 struct xsw_usage usage;
 size_t size=sizeof(usage);
 if (sysctlbyname("vm.swapusage",&usage,&size,NULL,0)!=0 || size!=sizeof(usage)) return -1;
 return usage.xsu_used;
}
*/
import "C"

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	marker = ".ramlab"
	mib    = 1 << 20
	proof  = "dd3e5d8ff490678599d36f2c49f7ab607621c0bd4a9764f49896055277137ff7"
)

// Both the exec gate and worker require a fresh private workspace created
// by this parent. A bare worker invocation must never replace user files.
func privateWorkerDir() bool {
	dir, err := os.Getwd()
	if err != nil || !strings.HasPrefix(filepath.Base(dir), "root") || !strings.HasPrefix(filepath.Base(filepath.Dir(dir)), "rb-ram-") || filepath.Dir(filepath.Dir(dir)) != "/private/tmp" {
		return false
	}
	return marked(dir, os.Getppid())
}

func marked(dir string, parent int) bool {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return false
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != marker || !entries[0].Type().IsRegular() {
		return false
	}
	b, err := os.ReadFile(filepath.Join(dir, marker))
	return err == nil && string(b) == fmt.Sprint(parent)
}

func exclusive(path string, data []byte) bool {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return false
	}
	_, err = f.Write(data)
	return f.Close() == nil && err == nil
}

// One process with no descendants. Touch every byte, then verify the buffer
// repeatedly at a deliberately limited rate. The footprint is sampled from
// outside the worker, only after it has published its own identity.
func worker() bool {
	b := make([]byte, 48*mib)
	for i := range b {
		b[i] = byte(i)
	}
	start := C.identity(C.int(os.Getpid()), C.int(os.Getppid()))
	if start <= 0 {
		return false
	}
	stamp := fmt.Sprintf("%d %d %d", os.Getpid(), start, time.Now().UnixMilli())
	if !exclusive("stamp", []byte(stamp)) || os.Link("stamp", "loaded") != nil || os.Remove("stamp") != nil {
		return false
	}
	var result [32]byte
	for range 9 {
		time.Sleep(90 * time.Millisecond)
		result = sha256.Sum256(b)
		if fmt.Sprintf("%x", result) != proof {
			return false
		}
	}
	return exclusive("done", []byte(fmt.Sprint(time.Now().UnixMilli()))) && exclusive("proof", result[:])
}

func footprint(root string) (*int64, int64) {
	var pid int
	var start, loaded int64
	data, err := os.ReadFile(filepath.Join(root, "loaded"))
	if err != nil {
		return nil, 0
	}
	if n, _ := fmt.Sscan(string(data), &pid, &start, &loaded); n != 3 {
		return nil, 0
	}
	v := int64(C.measured(C.int(pid), C.int64_t(start)))
	if v <= 0 {
		return nil, loaded
	}
	return &v, loaded
}

func swap() *int64 {
	v := int64(C.swap_used())
	if v < 0 {
		return nil
	}
	return &v
}
