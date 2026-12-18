//go:build !windows

package jobctl_test

import (
	"strings"
	"testing"
	"time"

	boshlog "github.com/cloudfoundry/bosh-utils/logger"
	fakesys "github.com/cloudfoundry/bosh-utils/system/fakes"

	"github.com/cloudfoundry/bosh-agent/v2/agent/applier/models"
	"github.com/cloudfoundry/bosh-agent/v2/jobctl"
	"github.com/cloudfoundry/bosh-agent/v2/jobsupervisor"
	"github.com/cloudfoundry/bosh-agent/v2/jobsupervisor/fakes"
	boshdir "github.com/cloudfoundry/bosh-agent/v2/settings/directories"
)

// The bosh-job-ctl rows of the lifecycle table, run against the real agent
// supervisor sharing a fake systemd with the command.

type instance struct {
	t         *testing.T
	fs        *fakesys.FakeFileSystem
	systemctl *fakes.FakeSystemctl
	dirs      boshdir.Provider
	jobs      []models.Job
	agent     jobsupervisor.JobSupervisor
	ctl       jobctl.Controller
}

func newInstance(t *testing.T) *instance {
	t.Helper()
	i := &instance{t: t, fs: fakesys.NewFakeFileSystem(), dirs: boshdir.NewProvider("/var/vcap")}
	i.systemctl = fakes.NewFakeSystemctl(i.fs)
	spec := `{"job":{"templates":[` +
		`{"name":"api","version":"1","schema_version":"2.0","supervisor":"bpm"},` +
		`{"name":"worker","version":"1","schema_version":"2.0","supervisor":"bpm"}]},` +
		`"rendered_templates_archive":{"sha1":"s","blobstore_id":"b"}}`
	i.must(i.fs.WriteFileString("/var/vcap/bosh/spec.json", spec))
	for _, job := range []string{"api", "worker"} {
		i.must(i.fs.WriteFileString("/var/vcap/jobs/"+job+"/config/bpm.yml", "processes:\n- name: web\n"))
		i.jobs = append(i.jobs, models.Job{Name: job, Supervisor: "bpm", SchemaVersion: "2.0"})
	}
	i.ctl = jobctl.New(i.fs, i.systemctl, i.dirs, time.Millisecond, time.Second)
	i.restartAgent()
	return i
}

func (i *instance) must(err error) {
	i.t.Helper()
	if err != nil {
		i.t.Fatal(err)
	}
}

func (i *instance) restartAgent() {
	systemd := jobsupervisor.NewSystemdJobSupervisor(i.fs, i.systemctl, boshlog.NewLogger(boshlog.LevelNone), i.dirs)
	i.agent = jobsupervisor.NewWrapperJobSupervisor(systemd, i.fs, i.dirs, boshlog.NewLogger(boshlog.LevelNone))
}

func (i *instance) recover(deferStart bool) {
	i.t.Helper()
	i.must(i.agent.(interface {
		RecoverBPMJobs([]models.Job, bool) error
	}).RecoverBPMJobs(i.jobs, deferStart))
}

func (i *instance) deployAndStart() {
	i.t.Helper()
	configurer := i.agent.(interface {
		ConfigureBPMJob(string, int, string, []string) error
	})
	for n, job := range i.jobs {
		i.must(configurer.ConfigureBPMJob(job.Name, n, "/var/vcap/jobs/"+job.Name+"/config/bpm.yml", nil))
	}
	i.must(i.agent.Reload())
	i.must(i.agent.Start())
	i.expect("running", map[string]string{"api/web": "running", "worker/web": "running"})
	i.systemctl.ClearCommands()
}

func (i *instance) expect(status string, processes map[string]string) {
	i.t.Helper()
	if got := i.agent.Status(); got != status {
		i.t.Fatalf("status = %q, want %q", got, status)
	}
	got, err := i.agent.Processes()
	i.must(err)
	if len(got) != len(processes) {
		i.t.Fatalf("process count = %d, want %d: %#v", len(got), len(processes), got)
	}
	seen := make(map[string]bool, len(got))
	for _, process := range got {
		if seen[process.Name] {
			i.t.Fatalf("duplicate process %s", process.Name)
		}
		seen[process.Name] = true
		state, ok := processes[process.Name]
		if !ok || state != process.State {
			i.t.Fatalf("process %s = %q, want %q", process.Name, process.State, processes[process.Name])
		}
	}
}

func TestBoshJobCtlStopAndStartOneJob(t *testing.T) {
	i := newInstance(t)
	i.deployAndStart()

	i.must(i.ctl.Run([]string{"stop", "api"}))
	if got := i.systemctl.LifecycleCommands(); len(got) != 1 || got[0] != "systemctl stop "+apiUnit {
		t.Fatalf("stop ran %q", got)
	}
	i.expect("stopped", map[string]string{"api/web": "stopped", "worker/web": "running"})

	// Agent restart keeps the local stop and starts nothing.
	i.restartAgent()
	i.recover(false)
	if got := i.systemctl.LifecycleCommands(); len(got) != 1 {
		t.Fatalf("agent restart touched units: %q", got)
	}
	i.expect("stopped", map[string]string{"api/web": "stopped", "worker/web": "running"})

	i.must(i.ctl.Run([]string{"start", "api"}))
	if got := i.systemctl.LifecycleCommands(); got[len(got)-1] != "systemctl start --no-block "+apiUnit {
		t.Fatalf("start ran %q", got)
	}
	i.expect("running", map[string]string{"api/web": "running", "worker/web": "running"})
}

func TestRecoveryOfMissingUnitsSkipsLocallyStoppedJobs(t *testing.T) {
	i := newInstance(t)
	i.deployAndStart()
	i.must(i.ctl.Run([]string{"stop", "api"}))
	// The agent died mid-install: a unit file is gone and the reload unconfirmed.
	i.must(i.fs.RemoveAll("/run/systemd/system/" + workerUnit))
	i.must(i.fs.RemoveAll("/var/vcap/data/bosh-agent/systemd-units-loaded.json"))
	i.systemctl.ClearCommands()

	i.restartAgent()
	i.recover(false)
	if got := i.systemctl.LifecycleCommands(); len(got) != 1 || got[0] != "systemctl start --no-block "+workerUnit {
		t.Fatalf("recovery ran %q, want only worker started", got)
	}
	i.expect("stopped", map[string]string{"api/web": "stopped", "worker/web": "running"})
}

func TestDirectorStopTakesPrecedenceOverLocalStops(t *testing.T) {
	i := newInstance(t)
	i.deployAndStart()
	i.must(i.ctl.Run([]string{"stop", "api"}))
	i.must(i.agent.StopAndWait())
	if stops, err := jobsupervisor.ReadLocalStops(i.fs, i.dirs); err != nil || len(stops) != 0 {
		t.Fatalf("Director stop did not clear local stops: %v %v", stops, err)
	}
	if err := i.ctl.Run([]string{"start", "api"}); err == nil || !strings.Contains(err.Error(), "stopped by the Director") {
		t.Fatalf("bosh-job-ctl start on a Director-stopped instance: %v", err)
	}
	i.expect("stopped", map[string]string{"api/web": "stopped", "worker/web": "stopped"})
	i.must(i.agent.Start())
	i.expect("running", map[string]string{"api/web": "running", "worker/web": "running"})
}

func TestRebootAfterBoshJobCtlStopStartsTheJob(t *testing.T) {
	i := newInstance(t)
	i.deployAndStart()
	i.must(i.ctl.Run([]string{"stop", "api"}))

	i.must(i.systemctl.Reboot())
	i.must(i.fs.RemoveAll("/var/vcap/data/sys/run")) // tmpfs
	i.restartAgent()
	i.recover(true)
	<-i.agent.(interface {
		StartRebootHooks(func(string) error) <-chan struct{}
	}).StartRebootHooks(func(string) error { return nil })
	i.expect("running", map[string]string{"api/web": "running", "worker/web": "running"})
}
