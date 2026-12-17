//go:build !windows

package jobsupervisor

// SetSystemdCPUCount fixes the CPU count the systemd supervisor's vitals
// divide CPU usage by.
func SetSystemdCPUCount(supervisor JobSupervisor, n int) {
	supervisor.(*systemdJobSupervisor).vitals.numCPU = n
}
