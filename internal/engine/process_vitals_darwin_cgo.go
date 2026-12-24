//go:build darwin && cgo

package engine

/*
#include <mach/mach.h>

static int cogos_task_rss(unsigned long long *out) {
	mach_task_basic_info_data_t info;
	mach_msg_type_number_t count = MACH_TASK_BASIC_INFO_COUNT;
	kern_return_t kr = task_info(mach_task_self(), MACH_TASK_BASIC_INFO, (task_info_t)&info, &count);
	if (kr != KERN_SUCCESS) {
		return (int)kr;
	}
	*out = (unsigned long long)info.resident_size;
	return 0;
}
*/
import "C"

import "fmt"

// rssBytesSelf returns the current resident size from Mach task_info. macOS
// has no cgo-free API for current RSS (getrusage reports only the peak).
// The kernel's fts5 build is already a cgo build, so this adds no new build
// requirement; a non-cgo build gets process_vitals_darwin_nocgo.go instead.
func rssBytesSelf() (uint64, error) {
	var out C.ulonglong
	if rc := C.cogos_task_rss(&out); rc != 0 {
		return 0, fmt.Errorf("process_vitals: task_info failed: %d", int(rc))
	}
	return uint64(out), nil
}
