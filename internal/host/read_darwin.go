package host

/*
#include <mach/mach.h>
#include <sys/sysctl.h>
#include <stdint.h>

static int load_ticks(uint64_t *busy, uint64_t *idle) {
 host_cpu_load_info_data_t info;
 mach_msg_type_number_t count = HOST_CPU_LOAD_INFO_COUNT;
 mach_port_t host = mach_host_self();
 kern_return_t result = host_statistics(host, HOST_CPU_LOAD_INFO, (host_info_t)&info, &count);
 mach_port_deallocate(mach_task_self(), host);
 if (result != KERN_SUCCESS || count != HOST_CPU_LOAD_INFO_COUNT) return 0;
 *busy = (uint64_t)info.cpu_ticks[CPU_STATE_USER] + info.cpu_ticks[CPU_STATE_SYSTEM] + info.cpu_ticks[CPU_STATE_NICE];
 *idle = info.cpu_ticks[CPU_STATE_IDLE];
 return 1;
}

static int used_swap(uint64_t *used) {
 struct xsw_usage usage;
 size_t size = sizeof(usage);
 if (sysctlbyname("vm.swapusage", &usage, &size, NULL, 0) || size != sizeof(usage)) return 0;
 *used = usage.xsu_used;
 return 1;
}

static int pressure_level(int32_t *level) {
 size_t size = sizeof(*level);
 return sysctlbyname("kern.memorystatus_vm_pressure_level", level, &size, NULL, 0) == 0 && size == sizeof(*level);
}
*/
import "C"

import (
	"syscall"
	"time"
)

func read(dir string) reading {
	r := reading{at: time.Now()}
	var busy, idle, swap C.uint64_t
	var level C.int32_t
	if C.load_ticks(&busy, &idle) != 0 {
		r.cpu = &ticks{uint64(busy), uint64(idle)}
	}
	if C.used_swap(&swap) != 0 {
		used := uint64(swap)
		r.swap = &used
	}
	if C.pressure_level(&level) != 0 {
		pressure := int32(level)
		r.pressure = &pressure
	}
	var st syscall.Statfs_t
	if syscall.Statfs(dir, &st) == nil {
		available := uint64(st.Bavail) * uint64(st.Bsize)
		r.disk = &available
	}
	return r
}
