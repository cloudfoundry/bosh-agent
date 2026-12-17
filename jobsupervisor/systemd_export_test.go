//go:build !windows

package jobsupervisor

import (
	"context"
	"time"
)

// SetSystemdCPUCount fixes the CPU count the systemd supervisor's vitals
// divide CPU usage by.
func SetSystemdCPUCount(supervisor JobSupervisor, n int) {
	supervisor.(*systemdJobSupervisor).vitals.numCPU = n
}

// NewSystemdFailurePoller returns one poll of a systemd supervisor's failure
// monitor; its state persists across calls, as in the monitoring loop.
func NewSystemdFailurePoller(supervisor JobSupervisor, handler JobFailureHandler, planned func() bool) func() {
	s := supervisor.(*systemdJobSupervisor)
	monitor := newSystemdFailureMonitor()
	return func() { s.pollJobFailures(monitor, handler, planned) }
}

// MonitorSystemdJobFailures runs the failure monitoring loop until ctx ends.
func MonitorSystemdJobFailures(ctx context.Context, supervisor JobSupervisor, handler JobFailureHandler, interval time.Duration) error {
	return supervisor.(*systemdJobSupervisor).monitorJobFailures(ctx, handler, nil, interval)
}
