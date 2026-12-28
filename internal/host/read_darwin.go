package host

/*
#include <sys/sysctl.h>
#include <stdint.h>
#include <mach/mach.h>

static int64_t free_pages_bytes(void) {
 vm_statistics64_data_t vm;
 mach_msg_type_number_t count = HOST_VM_INFO64_COUNT;
 host_t host = mach_host_self();
 kern_return_t result = host_statistics64(host, HOST_VM_INFO64, (host_info64_t)&vm, &count);
 mach_port_deallocate(mach_task_self(), host);
 if (result != KERN_SUCCESS || count < HOST_VM_INFO64_COUNT) return -1;
 return (int64_t)vm.free_count * vm_page_size;
}

static int swap_pages(uint64_t *ins,uint64_t *outs,uint64_t *page_size) {
 vm_statistics64_data_t vm;
 mach_msg_type_number_t count = HOST_VM_INFO64_COUNT;
 host_t host = mach_host_self();
 kern_return_t result = host_statistics64(host, HOST_VM_INFO64, (host_info64_t)&vm, &count);
 mach_port_deallocate(mach_task_self(), host);
 if (result != KERN_SUCCESS || count < HOST_VM_INFO64_COUNT) return -1;
 *ins=vm.swapins;
 *outs=vm.swapouts;
 *page_size=vm_page_size;
 return 0;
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

import "time"

// FreeBytes is the Darwin free page counter, not a guarantee of available RAM.
// Only read it on demand when recording a shadow decision.
func FreeBytes() *int64 {
	free := int64(C.free_pages_bytes())
	if free < 0 {
		return nil
	}
	return &free
}

func Pressure() *int32 {
	var level C.int32_t
	if C.pressure_level(&level) == 0 {
		return nil
	}
	value := int32(level)
	return &value
}

func read() reading {
	r := reading{at: time.Now()}
	var swap C.uint64_t
	if C.used_swap(&swap) != 0 {
		used := uint64(swap)
		r.swap = &used
	}
	r.pressure = Pressure()
	return r
}

func traffic() (*uint64, *uint64, uint64) {
	var in, out, size C.uint64_t
	if C.swap_pages(&in, &out, &size) != 0 {
		return nil, nil, 0
	}
	a, b := uint64(in), uint64(out)
	return &a, &b, uint64(size)
}
