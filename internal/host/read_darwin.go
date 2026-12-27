package host

/*
#include <sys/sysctl.h>
#include <stdint.h>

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

import "time"

func read() reading {
	r := reading{at: time.Now()}
	var swap C.uint64_t
	var level C.int32_t
	if C.used_swap(&swap) != 0 {
		used := uint64(swap)
		r.swap = &used
	}
	if C.pressure_level(&level) != 0 {
		pressure := int32(level)
		r.pressure = &pressure
	}
	return r
}
