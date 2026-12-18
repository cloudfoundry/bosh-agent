//go:build !windows

package jobsupervisor_test

import (
	"strings"
	"sync"
	"testing"

	boshlog "github.com/cloudfoundry/bosh-utils/logger"
	fakesys "github.com/cloudfoundry/bosh-utils/system/fakes"

	"github.com/cloudfoundry/bosh-agent/v2/agent/applier/models"
	"github.com/cloudfoundry/bosh-agent/v2/jobsupervisor"
	"github.com/cloudfoundry/bosh-agent/v2/jobsupervisor/fakes"
	boshdir "github.com/cloudfoundry/bosh-agent/v2/settings/directories"
)

// One test per agent-relevant row of the plan's lifecycle state-transition
// table, driving the real wrapper and systemd supervisor against a stateful
// systemctl fake.

const (
	apiUnit    = "bosh-job-api.web.service"
	workerUnit = "bosh-job-worker.web.service"
	target     = "bosh-jobs.target"
	drainDrop  = "/run/systemd/system/" + apiUnit + ".d/agent-drain.conf"
)

type lifecycle struct {
	t         *testing.T
	fs        *fakesys.FakeFileSystem
	systemctl *fakes.FakeSystemctl
	dirs      boshdir.Provider
	jobs      []models.Job
	sup       jobsupervisor.JobSupervisor

	mu     sync.Mutex
	events []string
}

func newLifecycle(t *testing.T) *lifecycle {
	t.Helper()
	l := &lifecycle{t: t, fs: fakesys.NewFakeFileSystem(), dirs: boshdir.NewProvider("/var/vcap")}
	l.systemctl = fakes.NewFakeSystemctl(l.fs)
	l.systemctl.BeforeCommand = func(command string) {
		if strings.HasPrefix(command, "systemctl start") || strings.HasPrefix(command, "systemctl stop") {
			l.event(command)
		}
	}
	for _, job := range []string{"api", "worker"} {
		if err := l.fs.WriteFileString("/var/vcap/jobs/"+job+"/config/bpm.yml", "processes:\n- name: web\n"); err != nil {
			t.Fatal(err)
		}
		l.jobs = append(l.jobs, models.Job{Name: job, Supervisor: "bpm", SchemaVersion: "2.0"})
	}
	l.newAgent()
	return l
}

func (l *lifecycle) event(event string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, event)
}

func (l *lifecycle) takeEvents() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	events := l.events
	l.events = nil
	return events
}

// newAgent models a new agent process: fresh in-memory supervisor state.
func (l *lifecycle) newAgent() {
	systemd := jobsupervisor.NewSystemdJobSupervisor(l.fs, l.systemctl, boshlog.NewLogger(boshlog.LevelNone), l.dirs)
	l.sup = jobsupervisor.NewWrapperJobSupervisor(systemd, l.fs, l.dirs, boshlog.NewLogger(boshlog.LevelNone))
}

func (l *lifecycle) must(err error) {
	l.t.Helper()
	if err != nil {
		l.t.Fatal(err)
	}
}

// apply mirrors the applier: Apply removes all jobs and reloads, then the
// start action's ConfigureJobs configures every job and reloads again.
func (l *lifecycle) apply() {
	l.t.Helper()
	l.must(l.sup.RemoveAllJobs())
	l.must(l.sup.Reload())
	l.sup.(interface{ BeginJobConfiguration() }).BeginJobConfiguration()
	configurer := l.sup.(interface {
		ConfigureBPMJob(string, int, string, []string) error
	})
	for i, job := range l.jobs {
		l.must(configurer.ConfigureBPMJob(job.Name, i, "/var/vcap/jobs/"+job.Name+"/config/bpm.yml", nil))
	}
	l.must(l.sup.Reload())
}

func (l *lifecycle) recover(deferStart bool) {
	l.t.Helper()
	l.must(l.sup.(interface {
		RecoverBPMJobs([]models.Job, bool) error
	}).RecoverBPMJobs(l.jobs, deferStart))
}

func (l *lifecycle) running() {
	l.t.Helper()
	l.apply()
	l.must(l.sup.Start())
	l.expectStatus("running")
	l.takeEvents()
	l.systemctl.ClearCommands()
}

func (l *lifecycle) expectStatus(want string) {
	l.t.Helper()
	if got := l.sup.Status(); got != want {
		l.t.Fatalf("status = %q, want %q (systemctl: %v)", got, want, l.systemctl.Commands())
	}
}

func (l *lifecycle) expectProcesses(want map[string]string) {
	l.t.Helper()
	processes, err := l.sup.Processes()
	l.must(err)
	if len(processes) != len(want) {
		l.t.Fatalf("processes = %#v, want %v", processes, want)
	}
	for _, process := range processes {
		if want[process.Name] != process.State {
			l.t.Fatalf("process %s = %q, want %q", process.Name, process.State, want[process.Name])
		}
	}
}

func (l *lifecycle) expectEvents(want ...string) {
	l.t.Helper()
	if got := l.takeEvents(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		l.t.Fatalf("events = %q, want %q", got, want)
	}
}

// targetEvents drops apply's stop of individual units, keeping target starts and stops.
func (l *lifecycle) targetEvents() []string {
	var result []string
	for _, event := range l.takeEvents() {
		if strings.HasSuffix(event, " "+target) {
			result = append(result, event)
		}
	}
	return result
}

func (l *lifecycle) reboot() {
	l.t.Helper()
	l.must(l.systemctl.Reboot())
	l.must(l.fs.RemoveAll("/var/vcap/data/sys/run")) // tmpfs
	l.takeEvents()
	l.newAgent()
}

func (l *lifecycle) runRebootHooks(failing string) {
	l.t.Helper()
	<-l.sup.(interface {
		StartRebootHooks(func(string) error) <-chan struct{}
	}).StartRebootHooks(func(script string) error {
		l.event(script)
		if script == failing {
			return errFake(script)
		}
		return nil
	})
}

type errFake string

func (e errFake) Error() string { return string(e) + " failed" }

func TestLifecycleFreshApply(t *testing.T) {
	l := newLifecycle(t)
	l.apply()
	if !l.fs.FileExists("/run/systemd/system/"+apiUnit) || !l.fs.FileExists("/run/systemd/system/"+target) {
		t.Fatal("apply did not write units to /run/systemd/system")
	}
	if !strings.Contains(strings.Join(l.systemctl.Commands(), "\n"), "systemctl daemon-reload") {
		t.Fatal("apply did not daemon-reload")
	}
	l.expectEvents()

	l.systemctl.OnStart = func(string) fakes.UnitState { return fakes.UnitState{ActiveState: "activating", SubState: "start"} }
	l.must(l.sup.Start())
	l.expectEvents("systemctl start --no-block " + target)
	l.expectStatus("starting")
	l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "active", SubState: "running"})
	l.expectStatus("starting")
	l.systemctl.Set(workerUnit, fakes.UnitState{ActiveState: "active", SubState: "running"})
	l.expectStatus("running")
}

func TestLifecycleBoshStop(t *testing.T) {
	l := newLifecycle(t)
	l.running()
	l.must(l.sup.Unmonitor())
	if contents, err := l.fs.ReadFileString(drainDrop); err != nil || !strings.Contains(contents, "Restart=no") {
		t.Fatalf("drain did not add a Restart=no drop-in: %q %v", contents, err)
	}
	intentAtStop := false
	l.systemctl.BeforeCommand = func(command string) {
		if command == "systemctl stop "+apiUnit+" "+workerUnit+" "+target {
			intentAtStop = l.fs.FileExists(jobsupervisor.SystemdStopIntentPath(l.dirs))
		}
	}
	l.must(l.sup.StopAndWait())
	if !intentAtStop {
		t.Fatal("stop intent must be persisted before stopping the target")
	}
	l.expectStatus("stopped")
	l.expectProcesses(map[string]string{"api/web": "stopped", "worker/web": "stopped"})
}

func TestLifecycleBoshStopReportsStoppedOnlyOnceUnitsAreInactive(t *testing.T) {
	l := newLifecycle(t)
	l.running()
	l.systemctl.Fail["systemctl stop"] = errFake("stop")
	if err := l.sup.Stop(); err == nil {
		t.Fatal("a failed stop must return an error")
	}
	if !l.fs.FileExists(jobsupervisor.SystemdStopIntentPath(l.dirs)) {
		t.Fatal("stop intent was not kept after a failed stop")
	}
	if got := l.sup.Status(); got == "stopped" {
		t.Fatal("reported stopped while units are still active")
	}
}

func TestLifecycleBoshStart(t *testing.T) {
	l := newLifecycle(t)
	l.running()
	l.must(l.sup.Unmonitor())
	l.must(l.sup.StopAndWait())
	l.must(jobsupervisor.WriteLocalStop(l.fs, l.dirs, jobsupervisor.LocalStop{Job: "api", Processes: []string{"api/web"}}))
	l.takeEvents()

	l.apply()
	l.must(l.sup.Start())
	if got := l.targetEvents(); len(got) != 1 || got[0] != "systemctl start --no-block "+target {
		t.Fatalf("start ran %q", got)
	}
	if l.fs.FileExists(drainDrop) || l.fs.FileExists(jobsupervisor.SystemdStopIntentPath(l.dirs)) {
		t.Fatal("start must remove drain drop-ins and the stop intent")
	}
	if stops, err := jobsupervisor.ReadLocalStops(l.fs, l.dirs); err != nil || len(stops) != 0 {
		t.Fatalf("start must clear local stops: %v %v", stops, err)
	}
	l.expectStatus("running")
}

func TestLifecycleRestart(t *testing.T) {
	l := newLifecycle(t)
	l.running()
	l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "active", SubState: "running", NRestarts: 2})
	l.must(l.sup.Unmonitor())
	l.must(l.sup.StopAndWait())
	l.apply()
	l.must(l.sup.Start())
	if got := l.targetEvents(); strings.Join(got, ",") != "systemctl stop "+apiUnit+" "+workerUnit+" "+target+",systemctl start --no-block "+target {
		t.Fatalf("restart ran %q", got)
	}
	if got := l.systemctl.State(apiUnit).NRestarts; got != 0 {
		t.Fatalf("restart did not reset the restart counter: %d", got)
	}
	l.expectStatus("running")
}

func TestLifecycleCrash(t *testing.T) {
	l := newLifecycle(t)
	l.running()
	l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "activating", SubState: "auto-restart"})
	l.expectStatus("failing")
	l.expectProcesses(map[string]string{"api/web": "failing", "worker/web": "running"})
	l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "activating", SubState: "start", NRestarts: 1})
	l.expectStatus("failing")
	l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "active", SubState: "running", NRestarts: 1})
	l.expectStatus("running")
	l.expectEvents()
}

func TestLifecycleCrashLoop(t *testing.T) {
	l := newLifecycle(t)
	l.running()
	for restarts := 1; restarts <= 5; restarts++ {
		l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "activating", SubState: "auto-restart", NRestarts: restarts})
		l.expectStatus("failing")
		l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "activating", SubState: "start", NRestarts: restarts})
		l.expectStatus("failing")
	}
	l.expectEvents()
}

func TestLifecycleNeverReady(t *testing.T) {
	l := newLifecycle(t)
	l.apply()
	l.systemctl.OnStart = func(string) fakes.UnitState { return fakes.UnitState{ActiveState: "activating", SubState: "start"} }
	l.must(l.sup.Start())
	l.expectStatus("starting")
	// ready_timeout fires: systemd kills the attempt and schedules a retry.
	l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "activating", SubState: "auto-restart"})
	l.systemctl.Set(workerUnit, fakes.UnitState{ActiveState: "active", SubState: "running"})
	l.expectStatus("failing")
	l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "activating", SubState: "start", NRestarts: 1})
	l.expectStatus("failing")
	l.expectProcesses(map[string]string{"api/web": "failing", "worker/web": "running"})
}

func TestLifecycleExitDuringDrain(t *testing.T) {
	l := newLifecycle(t)
	l.running()
	l.must(l.sup.Unmonitor())
	// The process exits by itself (like Diego's rep); Restart=no keeps it down.
	l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "inactive", SubState: "dead"})
	l.expectStatus("failing")
	l.expectEvents()
	l.must(l.sup.StopAndWait())
	l.expectStatus("stopped")
}

func TestLifecycleAgentRestart(t *testing.T) {
	l := newLifecycle(t)
	l.running()
	l.must(jobsupervisor.WriteLocalStop(l.fs, l.dirs, jobsupervisor.LocalStop{Job: "worker", Processes: []string{"worker/web"}}))
	l.systemctl.Set(workerUnit, fakes.UnitState{ActiveState: "inactive", SubState: "dead"})

	l.newAgent()
	l.recover(false)
	for _, command := range l.systemctl.Commands() {
		if !strings.HasPrefix(command, "systemctl show") && !strings.HasPrefix(command, "systemctl list-jobs") {
			t.Fatalf("agent restart touched units: %q", command)
		}
	}
	l.expectProcesses(map[string]string{"api/web": "running", "worker/web": "stopped"})
	l.expectStatus("stopped")
}

func TestLifecycleAgentRestartMidDrain(t *testing.T) {
	l := newLifecycle(t)
	l.running()
	l.must(l.sup.Unmonitor())
	l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "inactive", SubState: "dead"})

	l.newAgent()
	l.recover(false)
	l.expectEvents()
	if !l.fs.FileExists(drainDrop) {
		t.Fatal("recovery must keep the drain drop-in")
	}
	l.expectStatus("failing")

	// A Director start or deploy repairs it.
	l.apply()
	l.must(l.sup.Start())
	if l.fs.FileExists(drainDrop) {
		t.Fatal("Director start did not remove the drain drop-in")
	}
	l.expectStatus("running")
}

func TestLifecycleRebootRunning(t *testing.T) {
	l := newLifecycle(t)
	l.running()
	l.reboot()
	l.recover(true)
	if !l.fs.FileExists("/run/systemd/system/" + apiUnit) {
		t.Fatal("reboot recovery did not regenerate units")
	}
	l.expectEvents()
	l.runRebootHooks("")
	l.expectEvents("pre-start", "systemctl start --no-block "+target, "post-start")
	l.expectStatus("running")
}

func TestLifecycleRebootRunningWithAUnitFailingItsFirstTry(t *testing.T) {
	l := newLifecycle(t)
	l.running()
	l.reboot()
	l.recover(true)
	l.systemctl.OnStart = func(unit string) fakes.UnitState {
		if unit == workerUnit {
			return fakes.UnitState{ActiveState: "activating", SubState: "auto-restart"}
		}
		return fakes.UnitState{ActiveState: "active", SubState: "running"}
	}
	l.runRebootHooks("")
	l.expectEvents("pre-start", "systemctl start --no-block "+target)
	l.expectStatus("failing")
	// systemd recovers the unit later; that doesn't run post-start, and the
	// instance stays failing until the Director acts.
	l.systemctl.Set(workerUnit, fakes.UnitState{ActiveState: "active", SubState: "running", NRestarts: 1})
	l.expectStatus("failing")
	l.must(l.sup.Start())
	l.expectStatus("running")
}

func TestLifecycleRebootRunningWithAFailedPreStart(t *testing.T) {
	l := newLifecycle(t)
	l.running()
	l.reboot()
	l.recover(true)
	l.runRebootHooks("pre-start")
	l.expectEvents("pre-start")
	l.expectStatus("failing")
}

func TestLifecycleRebootAfterBoshStop(t *testing.T) {
	l := newLifecycle(t)
	l.running()
	l.must(l.sup.StopAndWait())
	l.reboot()
	// The app runs no reboot sequence when the stop intent is set
	// (app/recovery_test.go), so recovery runs without deferring.
	l.recover(false)
	l.expectEvents()
	l.expectStatus("stopped")
}

func TestLifecycleAgentKilledBetweenWritingUnitsAndInventory(t *testing.T) {
	l := newLifecycle(t)
	l.jobs = l.jobs[:1]
	l.running()
	oldInventory, err := l.fs.ReadFileString(jobsupervisor.SystemdInventoryPath(l.dirs))
	l.must(err)
	l.jobs = append(l.jobs, models.Job{Name: "worker", Supervisor: "bpm", SchemaVersion: "2.0"})
	l.apply()
	// The new units are on disk but the agent died before the inventory.
	l.must(l.fs.WriteFileString(jobsupervisor.SystemdInventoryPath(l.dirs), oldInventory))
	l.must(l.fs.RemoveAll("/var/vcap/data/bosh-agent/systemd-units-loaded.json"))
	l.systemctl.ClearCommands()

	l.newAgent()
	l.recover(false)
	inventory, err := l.fs.ReadFileString(jobsupervisor.SystemdInventoryPath(l.dirs))
	l.must(err)
	if !strings.Contains(inventory, workerUnit) {
		t.Fatalf("recovery did not rewrite the inventory: %s", inventory)
	}
	if !strings.Contains(strings.Join(l.systemctl.Commands(), "\n"), "systemctl daemon-reload") {
		t.Fatal("recovery did not daemon-reload the rewritten units")
	}
	l.expectStatus("running")
	if got := l.systemctl.State(apiUnit); got.NRestarts != 0 || got.ActiveState != "active" {
		t.Fatalf("recovery restarted the healthy api unit: %#v", got)
	}
}

func TestLifecycleAgentKilledAfterInventoryBeforeUnitsWereLoaded(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		l := newLifecycle(t)
		l.running()
		if stopped {
			l.must(l.sup.StopAndWait())
		}
		// Inventory written, but a unit file is missing and daemon-reload
		// was never confirmed.
		l.must(l.fs.RemoveAll("/run/systemd/system/" + workerUnit))
		l.must(l.fs.RemoveAll("/var/vcap/data/bosh-agent/systemd-units-loaded.json"))
		l.takeEvents()

		l.newAgent()
		l.recover(false)
		if !l.fs.FileExists("/run/systemd/system/" + workerUnit) {
			t.Fatal("recovery did not regenerate the missing unit")
		}
		if stopped {
			l.expectEvents()
			l.expectStatus("stopped")
		} else {
			l.expectEvents("systemctl start --no-block " + target)
			l.expectStatus("running")
		}
	}
}

func TestLifecycleApplyLeavesUnchangedJobsRunning(t *testing.T) {
	l := newLifecycle(t)
	l.running()
	l.apply()
	l.expectEvents()
	if got := l.systemctl.State(apiUnit); got.ActiveState != "active" {
		t.Fatalf("apply stopped an unchanged unit: %#v", got)
	}
	l.expectStatus("running")
}

func TestLifecycleApplyStopsOnlyRemovedJobs(t *testing.T) {
	l := newLifecycle(t)
	l.running()
	l.jobs = l.jobs[:1]
	stoppedWithFile := false
	l.systemctl.BeforeCommand = func(command string) {
		if strings.HasPrefix(command, "systemctl start") || strings.HasPrefix(command, "systemctl stop") {
			l.event(command)
		}
		if command == "systemctl stop --job-mode=ignore-dependencies "+workerUnit {
			stoppedWithFile = l.fs.FileExists("/run/systemd/system/" + workerUnit)
		}
	}
	l.apply()
	l.expectEvents("systemctl stop --job-mode=ignore-dependencies " + workerUnit)
	if !stoppedWithFile || l.fs.FileExists("/run/systemd/system/"+workerUnit) {
		t.Fatal("the removed job's unit was not stopped before its file was removed")
	}
	if got := l.systemctl.State(apiUnit); got.ActiveState != "active" {
		t.Fatalf("apply stopped the kept job: %#v", got)
	}
	l.expectStatus("running")
}
