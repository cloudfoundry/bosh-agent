//go:build !windows

package jobsupervisor_test

import (
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	boshlog "github.com/cloudfoundry/bosh-utils/logger"
	fakesys "github.com/cloudfoundry/bosh-utils/system/fakes"

	"github.com/cloudfoundry/bosh-agent/v2/jobsupervisor"
	"github.com/cloudfoundry/bosh-agent/v2/jobsupervisor/fakes"
	boshdir "github.com/cloudfoundry/bosh-agent/v2/settings/directories"
)

type uptimeGateFileSystem struct {
	*fakesys.FakeFileSystem
	armed   atomic.Bool
	reads   atomic.Int32
	read    chan struct{}
	release chan struct{}
}

func (fs *uptimeGateFileSystem) ReadFileString(path string) (string, error) {
	contents, err := fs.FakeFileSystem.ReadFileString(path)
	if path == "/proc/uptime" && fs.armed.Load() && fs.reads.Add(1) == 1 {
		close(fs.read)
		<-fs.release
	}
	return contents, err
}

// fakeProc is a /proc and /sys/fs/cgroup tree in a fake filesystem, with
// Glob answered from the files written.
type fakeProc struct {
	t     *testing.T
	fs    *fakesys.FakeFileSystem
	paths []string
}

func newFakeProc(t *testing.T, fs *fakesys.FakeFileSystem) *fakeProc {
	p := &fakeProc{t: t, fs: fs}
	fs.GlobStub = func(pattern string) ([]string, error) {
		var matches []string
		for _, path := range p.paths {
			if ok, err := filepath.Match(pattern, path); err == nil && ok && fs.FileExists(path) {
				matches = append(matches, path)
			}
		}
		return matches, nil
	}
	return p
}

func (p *fakeProc) write(path, contents string) {
	p.t.Helper()
	if err := p.fs.WriteFileString(path, contents); err != nil {
		p.t.Fatal(err)
	}
	p.paths = append(p.paths, path)
}

// process writes a process with its cgroup, its children (spread over its
// threads, as Go's os/exec forks from any thread) and its start time in
// clock ticks since boot.
func (p *fakeProc) process(pid, cgroup string, startTicks string, children ...string) {
	p.write("/proc/"+pid+"/cgroup", "0::"+cgroup+"\n")
	p.write("/proc/"+pid+"/stat", pid+" (proc name) S 1 1 1 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 "+startTicks+" 1000 100 18446744073709551615\n")
	p.write("/proc/"+pid+"/task/"+pid+"/children", "")
	for i, child := range children {
		p.write("/proc/"+pid+"/task/"+pid+"9"+string(rune('0'+i))+"/children", child+" ")
	}
}

func TestSystemdProcessesReportWorkloadScopeVitals(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	systemctl := fakes.NewFakeSystemctl(fs)
	proc := newFakeProc(t, fs)
	for _, job := range []string{"api", "worker", "lost"} {
		if err := fs.WriteFileString("/var/vcap/jobs/"+job+"/config/bpm.yml", "processes:\n- name: web\n"); err != nil {
			t.Fatal(err)
		}
	}
	supervisor := jobsupervisor.NewSystemdJobSupervisor(fs, systemctl, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap"))
	jobsupervisor.SetSystemdCPUCount(supervisor, 2)
	for _, job := range []string{"api", "worker", "lost"} {
		if err := supervisor.(interface {
			ConfigureBPMJob(string, int, string, []string) error
		}).ConfigureBPMJob(job, 0, "/var/vcap/jobs/"+job+"/config/bpm.yml", nil); err != nil {
			t.Fatal(err)
		}
	}
	api, worker, lost := "bosh-job-api.web.service", "bosh-job-worker.web.service", "bosh-job-lost.web.service"
	systemctl.Set(api, fakes.UnitState{ActiveState: "active", SubState: "running", MainPID: 100})
	systemctl.Set(worker, fakes.UnitState{ActiveState: "inactive", SubState: "dead"})
	systemctl.Set(lost, fakes.UnitState{ActiveState: "active", SubState: "running", MainPID: 500})

	// api: bpm run (100) -> runc (200) -> container init (300) in BPM's
	// sibling scope. The unit's cgroup holds only bpm and runc.
	unitCgroup := "/system.slice/" + api
	scope := "/system.slice/any-name-bpm-picks.scope"
	proc.process("100", unitCgroup, "9000", "200")
	proc.process("200", unitCgroup, "9500", "300")
	proc.process("300", scope, "10000")
	proc.write("/sys/fs/cgroup"+unitCgroup+"/memory.stat", "anon 900000000\nfile_mapped 0\n")
	proc.write("/sys/fs/cgroup"+unitCgroup+"/cpu.stat", "usage_usec 900000000\n")
	proc.write("/sys/fs/cgroup"+scope+"/memory.stat", "anon 2097152\nfile 734003200\nfile_mapped 1048576\ninactive_file 1000\n")
	proc.write("/sys/fs/cgroup"+scope+"/cpu.stat", "usage_usec 5000000\nuser_usec 4000000\n")
	// lost: the workload's scope is gone (cgroup reported deleted).
	proc.process("500", "/system.slice/"+lost, "9000", "600")
	proc.process("600", "/system.slice/gone.scope (deleted)", "9000")
	proc.write("/proc/uptime", "400.25 1500.00\n")
	proc.write("/proc/meminfo", "MemTotal:        1024000 kB\nMemFree:          512000 kB\n")

	processes, err := supervisor.Processes()
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]jobsupervisor.Process{}
	for _, process := range processes {
		byName[process.Name] = process
	}
	got := byName["api/web"]
	// Uptime: start 10000 ticks = 100s after boot, now 400.25s after boot.
	// Memory: anon + file_mapped of the scope (3072 KiB), not page cache or
	// the unit's cgroup; percent of MemTotal to one decimal, as Monit.
	if got.State != "running" || got.Uptime.Secs != 300 || got.Memory.Kb != 3072 || got.Memory.Percent != 0.3 || got.CPU.Total != 0 {
		t.Fatalf("first sample of api/web = %#v", got)
	}
	if w := byName["worker/web"]; w.State != "failing" || w.Uptime.Secs != 0 || w.Memory.Kb != 0 || w.CPU.Total != 0 {
		t.Fatalf("an inactive process must report no vitals: %#v", w)
	}
	if l := byName["lost/web"]; l.State != "running" || l.Memory.Kb != 0 || l.Uptime.Secs != 0 {
		t.Fatalf("a process whose workload scope is gone must report no vitals: %#v", l)
	}

	// CPU is the scope's usage between two samples over elapsed time on the
	// same clock (/proc/uptime), as a share of all CPUs: 5s of CPU over 10s
	// on 2 CPUs is 25%.
	proc.write("/sys/fs/cgroup"+scope+"/cpu.stat", "usage_usec 10000000\n")
	proc.write("/proc/uptime", "410.25 1520.00\n")
	systemctl.ClearCommands()
	processes, err = supervisor.Processes()
	if err != nil {
		t.Fatal(err)
	}
	for _, process := range processes {
		if process.Name == "api/web" && (process.CPU.Total != 25 || process.Uptime.Secs != 310) {
			t.Fatalf("second sample of api/web = %#v", process)
		}
	}
	var shows int
	for _, command := range systemctl.Commands() {
		if strings.HasPrefix(command, "systemctl show") {
			shows++
			if !strings.Contains(command, api) || !strings.Contains(command, worker) || !strings.Contains(command, lost) {
				t.Fatalf("show must batch every unit: %q", command)
			}
		}
	}
	if shows != 1 || len(systemctl.Commands()) > 2 {
		t.Fatalf("vitals must come from one batched query plus files, got %q", systemctl.Commands())
	}
}

func TestSystemdProcessesResetCPUSampleWhenTheWorkloadRestarts(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	systemctl := fakes.NewFakeSystemctl(fs)
	proc := newFakeProc(t, fs)
	if err := fs.WriteFileString("/var/vcap/jobs/api/config/bpm.yml", "processes:\n- name: web\n"); err != nil {
		t.Fatal(err)
	}
	supervisor := jobsupervisor.NewSystemdJobSupervisor(fs, systemctl, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap"))
	jobsupervisor.SetSystemdCPUCount(supervisor, 1)
	if err := supervisor.(interface {
		ConfigureBPMJob(string, int, string, []string) error
	}).ConfigureBPMJob("api", 0, "/var/vcap/jobs/api/config/bpm.yml", nil); err != nil {
		t.Fatal(err)
	}
	unit := "bosh-job-api.web.service"
	systemctl.Set(unit, fakes.UnitState{ActiveState: "active", SubState: "running", MainPID: 100})
	proc.process("100", "/system.slice/"+unit, "100", "300")
	proc.process("300", "/system.slice/first.scope", "100")
	proc.write("/sys/fs/cgroup/system.slice/first.scope/cpu.stat", "usage_usec 50000000\n")
	proc.write("/sys/fs/cgroup/system.slice/first.scope/memory.stat", "anon 4096\n")
	proc.write("/proc/uptime", "100.00 1.00\n")
	proc.write("/proc/meminfo", "MemTotal: 1000 kB\n")
	if _, err := supervisor.Processes(); err != nil {
		t.Fatal(err)
	}
	// A new container (new scope) with a lower counter must not produce a
	// negative or carried-over rate.
	proc.process("100", "/system.slice/"+unit, "100", "301")
	proc.process("301", "/system.slice/second.scope", "9000")
	proc.write("/sys/fs/cgroup/system.slice/second.scope/cpu.stat", "usage_usec 1000\n")
	proc.write("/sys/fs/cgroup/system.slice/second.scope/memory.stat", "anon 4096\n")
	proc.write("/proc/uptime", "110.00 1.00\n")
	processes, err := supervisor.Processes()
	if err != nil {
		t.Fatal(err)
	}
	if len(processes) != 1 || processes[0].CPU.Total != 0 || processes[0].Uptime.Secs != 20 {
		t.Fatalf("restarted workload = %#v", processes)
	}
}

func TestSystemdProcessesSerializeUptimeAndCPUSamples(t *testing.T) {
	baseFS := fakesys.NewFakeFileSystem()
	fs := &uptimeGateFileSystem{FakeFileSystem: baseFS, read: make(chan struct{}), release: make(chan struct{})}
	systemctl := fakes.NewFakeSystemctl(baseFS)
	proc := newFakeProc(t, baseFS)
	if err := baseFS.WriteFileString("/var/vcap/jobs/api/config/bpm.yml", "processes:\n- name: web\n"); err != nil {
		t.Fatal(err)
	}
	supervisor := jobsupervisor.NewSystemdJobSupervisor(fs, systemctl, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap"))
	jobsupervisor.SetSystemdCPUCount(supervisor, 1)
	if err := supervisor.(interface {
		ConfigureBPMJob(string, int, string, []string) error
	}).ConfigureBPMJob("api", 0, "/var/vcap/jobs/api/config/bpm.yml", nil); err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Start(); err != nil {
		t.Fatal(err)
	}
	unit := "bosh-job-api.web.service"
	systemctl.Set(unit, fakes.UnitState{ActiveState: "active", SubState: "running", MainPID: 100})
	proc.process("100", "/system.slice/"+unit, "100", "200")
	proc.process("200", "/system.slice/workload.scope", "200")
	proc.write("/sys/fs/cgroup/system.slice/workload.scope/memory.stat", "anon 4096\n")
	proc.write("/sys/fs/cgroup/system.slice/workload.scope/cpu.stat", "usage_usec 0\n")
	proc.write("/proc/uptime", "100.00 1.00\n")
	proc.write("/proc/meminfo", "MemTotal: 1000 kB\n")
	if _, err := supervisor.Processes(); err != nil {
		t.Fatal(err)
	}
	proc.write("/proc/uptime", "110.00 1.00\n")
	proc.write("/sys/fs/cgroup/system.slice/workload.scope/cpu.stat", "usage_usec 10000000\n")
	fs.armed.Store(true)
	firstDone := make(chan error, 1)
	go func() {
		_, err := supervisor.Processes()
		firstDone <- err
	}()
	<-fs.read
	if err := baseFS.WriteFileString("/proc/uptime", "120.00 1.00\n"); err != nil {
		t.Fatal(err)
	}
	if err := baseFS.WriteFileString("/sys/fs/cgroup/system.slice/workload.scope/cpu.stat", "usage_usec 20000000\n"); err != nil {
		t.Fatal(err)
	}
	secondDone := make(chan error, 1)
	go func() {
		_, err := supervisor.Processes()
		secondDone <- err
	}()
	secondFinished := false
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatal(err)
		}
		secondFinished = true
	case <-time.After(20 * time.Millisecond):
	}
	close(fs.release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	if !secondFinished {
		if err := <-secondDone; err != nil {
			t.Fatal(err)
		}
	}
	if err := baseFS.WriteFileString("/proc/uptime", "130.00 1.00\n"); err != nil {
		t.Fatal(err)
	}
	if err := baseFS.WriteFileString("/sys/fs/cgroup/system.slice/workload.scope/cpu.stat", "usage_usec 30000000\n"); err != nil {
		t.Fatal(err)
	}
	processes, err := supervisor.Processes()
	if err != nil {
		t.Fatal(err)
	}
	for _, process := range processes {
		if process.Name == "api/web" {
			if process.CPU.Total != 100 {
				t.Fatalf("CPU sample used an out-of-order uptime: %#v", process.CPU)
			}
			return
		}
	}
	t.Fatal("api/web process was not reported")
}
