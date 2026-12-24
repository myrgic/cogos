//go:build !linux && !darwin

package engine

import "errors"

var errProcessVitalUnsupported = errors.New("process_vitals: not supported on this platform")

// cpuSecondsSelf and rssBytesSelf have no implementation here yet (Windows
// would use GetProcessTimes / GetProcessMemoryInfo); the fields are omitted.
func cpuSecondsSelf() (float64, error) { return 0, errProcessVitalUnsupported }
func rssBytesSelf() (uint64, error)    { return 0, errProcessVitalUnsupported }
