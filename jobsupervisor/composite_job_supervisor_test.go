//go:build !windows

package jobsupervisor_test

import (
	"testing"

	"github.com/cloudfoundry/bosh-agent/v2/agent/applier/models"

	"github.com/cloudfoundry/bosh-agent/v2/jobsupervisor"
	"github.com/cloudfoundry/bosh-agent/v2/jobsupervisor/fakes"
	boshdir "github.com/cloudfoundry/bosh-agent/v2/settings/directories"
	boshlog "github.com/cloudfoundry/bosh-utils/logger"
	fakesys "github.com/cloudfoundry/bosh-utils/system/fakes"
)

func TestCompositeSupervisorTracksRegistrationByIdentity(t *testing.T) {
	monit := fakes.NewFakeJobSupervisor()
	systemd := fakes.NewFakeJobSupervisor()
	monit.StatusStatus = "running"
	systemd.StatusStatus = "running"
	composite := jobsupervisor.NewCompositeJobSupervisor(monit, systemd, boshlog.NewLogger(boshlog.LevelNone))
	if got := composite.Status(); got != "unknown" {
		t.Fatalf("unconfigured composite must not infer health from empty registrations, got %q", got)
	}
	if err := composite.AddJob("api", 0, "/jobs/api/monit"); err != nil {
		t.Fatal(err)
	}
	if err := composite.AddJob("api", 0, "/jobs/api/monit"); err != nil {
		t.Fatal(err)
	}
	if len(monit.AddJobArgs) != 1 {
		t.Fatalf("same registration was duplicated: %#v", monit.AddJobArgs)
	}
	if got := composite.Status(); got != "running" {
		t.Fatalf("registered delegate status was not reported: got %q", got)
	}
}

func TestCompositeSupervisorKeepsInstalledRegistrationsDuringConfiguration(t *testing.T) {
	monit := fakes.NewFakeJobSupervisor()
	systemd := fakes.NewFakeJobSupervisor()
	composite := jobsupervisor.NewCompositeJobSupervisor(monit, systemd, boshlog.NewLogger(boshlog.LevelNone))
	if err := composite.AddJob("legacy", 0, "/jobs/legacy/monit"); err != nil {
		t.Fatal(err)
	}
	composite.(interface{ BeginJobConfiguration() }).BeginJobConfiguration()
	if err := composite.Stop(); err != nil {
		t.Fatal(err)
	}
	if !monit.Stopped {
		t.Fatal("Director stop could not reach the installed Monit jobs during configuration")
	}
}

func TestCompositeSupervisorReportsFailingWhenBPMRecoveryFails(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	runner := fakesys.NewFakeCmdRunner()
	monit := fakes.NewFakeJobSupervisor()
	monit.ProcessesStatus = []jobsupervisor.Process{{Name: "api/web", State: "failing"}}
	systemd := jobsupervisor.NewSystemdJobSupervisor(fs, runner, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap"))
	composite := jobsupervisor.NewCompositeJobSupervisor(monit, systemd, boshlog.NewLogger(boshlog.LevelNone))
	if err := composite.AddJob("api", 0, "/jobs/api/monit"); err != nil {
		t.Fatal(err)
	}
	recoverer := composite.(interface {
		RecoverBPMJobs([]models.Job, bool) error
	})
	if err := recoverer.RecoverBPMJobs([]models.Job{{Name: "db", Supervisor: "bpm", SchemaVersion: "2.0"}}, false); err == nil {
		t.Fatal("recovery unexpectedly succeeded without db's BPM config")
	}
	if got := composite.Status(); got != "failing" {
		t.Fatalf("status after BPM recovery failure = %q, want failing", got)
	}
	if err := jobsupervisor.WriteLocalStop(fs, boshdir.NewProvider("/var/vcap"), jobsupervisor.LocalStop{Job: "api", Processes: []string{"api/web"}}); err != nil {
		t.Fatal(err)
	}
	wrapper := jobsupervisor.NewWrapperJobSupervisor(composite, fs, boshdir.NewProvider("/var/vcap"), boshlog.NewLogger(boshlog.LevelNone))
	if got := wrapper.Status(); got != "failing" {
		t.Fatalf("local stop hid BPM recovery failure: status = %q", got)
	}
}

type monitStarterFake struct {
	*fakes.FakeJobSupervisor
	monitJobStarts int
}

func (f *monitStarterFake) StartMonitJobs() error {
	f.monitJobStarts++
	return nil
}

func TestCompositeSupervisorStartsOnlyMonitJobsAfterReboot(t *testing.T) {
	for _, test := range []struct {
		name string
		jobs []models.Job
		want int
	}{
		{name: "with Monit jobs", jobs: []models.Job{{Name: "legacy"}, {Name: "api", SchemaVersion: "2.0"}}, want: 1},
		{name: "without Monit jobs", jobs: []models.Job{{Name: "api", SchemaVersion: "2.0"}}, want: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			monit := &monitStarterFake{FakeJobSupervisor: fakes.NewFakeJobSupervisor()}
			systemd := fakes.NewFakeJobSupervisor()
			composite := jobsupervisor.NewCompositeJobSupervisor(monit, systemd, boshlog.NewLogger(boshlog.LevelNone))
			wrapper := jobsupervisor.NewWrapperJobSupervisor(composite, fakesys.NewFakeFileSystem(), boshdir.NewProvider("/var/vcap"), boshlog.NewLogger(boshlog.LevelNone))
			recoverer := wrapper.(interface {
				RecoverBPMJobs([]models.Job, bool) error
			})
			if err := recoverer.RecoverBPMJobs(test.jobs, true); err != nil {
				t.Fatal(err)
			}
			if err := wrapper.(interface{ StartMonitJobs() error }).StartMonitJobs(); err != nil {
				t.Fatal(err)
			}
			if monit.monitJobStarts != test.want || monit.Started || systemd.Started {
				t.Fatalf("monit job starts = %d (want %d), monit.Start=%v, systemd.Start=%v", monit.monitJobStarts, test.want, monit.Started, systemd.Started)
			}
		})
	}
}

// An apply removes every job from memory before the next start configures
// them again. On a Director-stopped instance the empty set in between must
// read stopped, as Monit reports from its marker, never running.
func TestDirectorStoppedInstanceWithRemovedJobsIsNotHealthy(t *testing.T) {
	for _, marker := range []string{"/var/vcap/monit/stopped", "/var/vcap/data/bosh-agent/systemd-stopped"} {
		t.Run(marker, func(t *testing.T) {
			fs := fakesys.NewFakeFileSystem()
			monit := fakes.NewFakeJobSupervisor()
			systemd := fakes.NewFakeJobSupervisor()
			monit.StatusStatus, systemd.StatusStatus = "stopped", "stopped"
			composite := jobsupervisor.NewCompositeJobSupervisor(monit, systemd, boshlog.NewLogger(boshlog.LevelNone))
			wrapper := jobsupervisor.NewWrapperJobSupervisor(composite, fs, boshdir.NewProvider("/var/vcap"), boshlog.NewLogger(boshlog.LevelNone))
			recoverer := wrapper.(interface {
				RecoverBPMJobs([]models.Job, bool) error
			})
			if err := recoverer.RecoverBPMJobs([]models.Job{{Name: "legacy"}, {Name: "api", SchemaVersion: "2.0", Supervisor: "bpm"}}, false); err != nil {
				t.Fatal(err)
			}
			if err := fs.WriteFileString(marker, "stopped"); err != nil {
				t.Fatal(err)
			}
			if got := wrapper.Status(); got != "stopped" {
				t.Fatalf("stopped instance = %q", got)
			}
			if err := wrapper.RemoveAllJobs(); err != nil {
				t.Fatal(err)
			}
			if got := wrapper.Status(); got != "stopped" {
				t.Fatalf("Director-stopped instance with jobs removed by apply = %q, want stopped", got)
			}
			if err := fs.RemoveAll(marker); err != nil {
				t.Fatal(err)
			}
			if got := wrapper.Status(); got != "running" {
				t.Fatalf("configured instance with no jobs and no stop = %q, want running", got)
			}
		})
	}
}
