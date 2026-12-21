//go:build !windows

package jobsupervisor

import (
	"math"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"

	bosherr "github.com/cloudfoundry/bosh-utils/errors"
	boshsys "github.com/cloudfoundry/bosh-utils/system"
)

// clockTicksPerSecond is USER_HZ, the unit of start times in /proc/<pid>/stat;
// Linux fixes it at 100 for every architecture.
const clockTicksPerSecond = 100

// systemdVitals reads a BPM process's vitals from its workload's cgroup.
// The unit's MainPID is the container's init, which runc puts in a scope under
// system.slice rather than in the unit's cgroup, so the unit's own accounting
// misses the workload. The scope is read from the MainPID's cgroup, which
// avoids depending on how BPM names it. All reads are files; no command runs
// per process.
//
// Units match Monit's: uptime in seconds; memory as resident kilobytes
// (anon + file_mapped from memory.stat, so page cache isn't counted, like
// Monit's RSS) and percent of MemTotal; CPU as percent of all CPUs between
// two samples. Uptime and the CPU interval both use the boot clock (start
// ticks in /proc/<pid>/stat against /proc/uptime).
type systemdVitals struct {
	fs     boshsys.FileSystem
	numCPU int

	mu      sync.Mutex
	samples map[string]cpuSample
}

type cpuSample struct {
	scope     string
	usageUsec float64
	uptime    float64
}

func newSystemdVitals(fs boshsys.FileSystem) *systemdVitals {
	return &systemdVitals{fs: fs, numCPU: runtime.NumCPU(), samples: map[string]cpuSample{}}
}

// collect returns vitals for each unit's workload, keyed by unit. Units whose
// workload can't be found are left out.
func (v *systemdVitals) collect(mainPIDs map[string]int) map[string]Process {
	result := make(map[string]Process, len(mainPIDs))
	v.mu.Lock()
	defer v.mu.Unlock()
	uptime, err := v.uptime()
	if err != nil {
		return result
	}
	memTotalKb := v.memTotalKb()

	for unit := range v.samples {
		if _, found := mainPIDs[unit]; !found {
			delete(v.samples, unit)
		}
	}
	for unit, mainPID := range mainPIDs {
		pid, scope, found := v.workload(mainPID)
		if !found {
			delete(v.samples, unit)
			continue
		}
		var process Process
		if started, err := v.startTicks(pid); err == nil && uptime >= started/clockTicksPerSecond {
			process.Uptime.Secs = int(uptime - started/clockTicksPerSecond)
		}
		if stat, err := v.keyValues(filepath.Join("/sys/fs/cgroup", scope, "memory.stat")); err == nil {
			process.Memory.Kb = int((stat["anon"] + stat["file_mapped"]) / 1024)
			if memTotalKb > 0 {
				process.Memory.Percent = roundTenth(float64(process.Memory.Kb) / memTotalKb * 100)
			}
		}
		if stat, err := v.keyValues(filepath.Join("/sys/fs/cgroup", scope, "cpu.stat")); err == nil {
			current := cpuSample{scope: scope, usageUsec: stat["usage_usec"], uptime: uptime}
			previous, found := v.samples[unit]
			if found && previous.scope == scope && current.usageUsec >= previous.usageUsec && current.uptime > previous.uptime && v.numCPU > 0 {
				used := (current.usageUsec - previous.usageUsec) / 1e6
				process.CPU.Total = roundTenth(used / ((current.uptime - previous.uptime) * float64(v.numCPU)) * 100)
			}
			v.samples[unit] = current
		}
		result[unit] = process
	}
	return result
}

// workload is the unit's MainPID, the container's init, and its scope. A main
// PID outside a .scope is not a BPM container.
func (v *systemdVitals) workload(mainPID int) (int, string, bool) {
	if mainPID <= 0 {
		return 0, "", false
	}
	cgroup, err := v.cgroup(mainPID)
	if err != nil || !strings.HasSuffix(cgroup, ".scope") {
		return 0, "", false
	}
	return mainPID, cgroup, true
}

// cgroup is pid's cgroup v2 path; a removed cgroup is an error.
func (v *systemdVitals) cgroup(pid int) (string, error) {
	contents, err := v.fs.ReadFileString(filepath.Join("/proc", strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(contents, "\n") {
		if path, ok := strings.CutPrefix(line, "0::"); ok && !strings.HasSuffix(path, " (deleted)") {
			return path, nil
		}
	}
	return "", bosherr.Errorf("No cgroup v2 path for process %d", pid)
}

// startTicks is field 22 of /proc/<pid>/stat, counted after the
// parenthesized command name, which may contain spaces.
func (v *systemdVitals) startTicks(pid int) (float64, error) {
	contents, err := v.fs.ReadFileString(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, err
	}
	end := strings.LastIndex(contents, ")")
	if end < 0 {
		return 0, bosherr.Errorf("Parsing /proc/%d/stat", pid)
	}
	fields := strings.Fields(contents[end+1:])
	const startTimeField = 22 - 3 // fields[0] is field 3 (state)
	if len(fields) <= startTimeField {
		return 0, bosherr.Errorf("Parsing /proc/%d/stat", pid)
	}
	return strconv.ParseFloat(fields[startTimeField], 64)
}

func (v *systemdVitals) uptime() (float64, error) {
	contents, err := v.fs.ReadFileString("/proc/uptime")
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(contents)
	if len(fields) == 0 {
		return 0, bosherr.Error("Parsing /proc/uptime")
	}
	return strconv.ParseFloat(fields[0], 64)
}

func (v *systemdVitals) memTotalKb() float64 {
	contents, err := v.fs.ReadFileString("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(contents, "\n") {
		if value, ok := strings.CutPrefix(line, "MemTotal:"); ok {
			fields := strings.Fields(value)
			if len(fields) > 0 {
				total, _ := strconv.ParseFloat(fields[0], 64) //nolint:errcheck
				return total
			}
		}
	}
	return 0
}

// keyValues parses a flat-keyed cgroup file such as memory.stat or cpu.stat.
func (v *systemdVitals) keyValues(path string) (map[string]float64, error) {
	contents, err := v.fs.ReadFileString(path)
	if err != nil {
		return nil, err
	}
	result := map[string]float64{}
	for _, line := range strings.Split(contents, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		if value, err := strconv.ParseFloat(fields[1], 64); err == nil {
			result[fields[0]] = value
		}
	}
	return result, nil
}

func roundTenth(value float64) float64 {
	return math.Round(value*10) / 10
}
