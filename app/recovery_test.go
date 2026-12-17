package app

import (
	"errors"
	"strings"
	"testing"

	boshlog "github.com/cloudfoundry/bosh-utils/logger"
	"github.com/cloudfoundry/bosh-utils/logger/loggerfakes"
	fakesys "github.com/cloudfoundry/bosh-utils/system/fakes"

	"github.com/cloudfoundry/bosh-agent/v2/agent/applier/applyspec"
	fakeapplyspec "github.com/cloudfoundry/bosh-agent/v2/agent/applier/applyspec/fakes"
	"github.com/cloudfoundry/bosh-agent/v2/agent/applier/models"
	boshscript "github.com/cloudfoundry/bosh-agent/v2/agent/script"
	"github.com/cloudfoundry/bosh-agent/v2/agent/script/scriptfakes"
	"github.com/cloudfoundry/bosh-agent/v2/jobsupervisor/fakes"
	boshdirs "github.com/cloudfoundry/bosh-agent/v2/settings/directories"
)

type recoveringSupervisor struct {
	*fakes.FakeJobSupervisor
	recovered  []models.Job
	deferStart *bool
	runScript  func(string) error

	monitStarts   int
	monitStartErr error
	recoveryErr   error
}

func (s *recoveringSupervisor) StartMonitJobs() error {
	s.monitStarts++
	return s.monitStartErr
}

func (s *recoveringSupervisor) RecoverBPMJobs(jobs []models.Job, deferStart bool) error {
	s.recovered, s.deferStart = jobs, &deferStart
	return s.recoveryErr
}

func (s *recoveringSupervisor) StartRebootHooks(runScript func(string) error) <-chan struct{} {
	s.runScript = runScript
	done := make(chan struct{})
	close(done)
	return done
}

const bootIDPath = "/proc/sys/kernel/random/boot_id"

func recoveryFixture(t *testing.T, persistedBootID string, withSpec bool) (*fakesys.FakeFileSystem, *fakeapplyspec.FakeV1Service, *recoveringSupervisor) {
	t.Helper()
	fs := fakesys.NewFakeFileSystem()
	if err := fs.WriteFileString(bootIDPath, "new-boot\n"); err != nil {
		t.Fatal(err)
	}
	if persistedBootID != "" {
		if err := fs.WriteFileString("/var/vcap/data/bosh-agent/boot-id", persistedBootID); err != nil {
			t.Fatal(err)
		}
	}
	specService := fakeapplyspec.NewFakeV1Service()
	if withSpec {
		if err := fs.WriteFileString("/var/vcap/bosh/spec.json", "{}"); err != nil {
			t.Fatal(err)
		}
		specService.Spec.RenderedTemplatesArchiveSpec = &applyspec.RenderedTemplatesArchiveSpec{}
		specService.Spec.JobSpec.JobTemplateSpecs = []applyspec.JobTemplateSpec{
			{Name: "legacy"},
			{Name: "api", SchemaVersion: "2.0", Supervisor: "bpm"},
			{Name: "tool", SchemaVersion: "2.0", Supervisor: "none"},
		}
	}
	return fs, specService, &recoveringSupervisor{FakeJobSupervisor: fakes.NewFakeJobSupervisor()}
}

func TestRecoveryAfterRebootRunsTheHooksForSchemaVersion2Jobs(t *testing.T) {
	fs, specService, supervisor := recoveryFixture(t, "old-boot", true)
	startHooks, err := recoverJobs(fs, boshdirs.NewProvider("/var/vcap"), specService, "/var/vcap/bosh/spec.json", bootIDPath, supervisor, boshlog.NewLogger(boshlog.LevelNone))
	if err != nil {
		t.Fatal(err)
	}
	if len(supervisor.recovered) != 3 || supervisor.deferStart == nil || !*supervisor.deferStart {
		t.Fatalf("reboot recovery must defer starting to the reboot sequence: %v %v", supervisor.recovered, supervisor.deferStart)
	}
	if startHooks == nil {
		t.Fatal("reboot did not schedule the reboot sequence")
	}
	provider := &scriptfakes.FakeJobScriptProvider{}
	provider.NewParallelScriptReturns(&scriptfakes.FakeCancellableScript{})
	var ran []string
	provider.NewScriptStub = func(job, script string, _ map[string]string) boshscript.Script {
		ran = append(ran, job+"/"+script)
		return &scriptfakes.FakeScript{}
	}
	startHooks(provider)
	if err := supervisor.runScript("pre-start"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(ran, ",") != "api/pre-start,tool/pre-start" {
		t.Fatalf("reboot hooks ran for %v, want only schema_version 2 jobs", ran)
	}
}

func TestRecoveryWithoutARebootOrWithADirectorStopRunsNoHooks(t *testing.T) {
	for name, setup := range map[string]func(*fakesys.FakeFileSystem){
		"agent restart": func(fs *fakesys.FakeFileSystem) {
			fs.WriteFileString("/var/vcap/data/bosh-agent/boot-id", "new-boot") //nolint:errcheck
		},
		"reboot after bosh stop (systemd)": func(fs *fakesys.FakeFileSystem) {
			fs.WriteFileString("/var/vcap/data/bosh-agent/systemd-stopped", "") //nolint:errcheck
		},
		"reboot after bosh stop (monit)": func(fs *fakesys.FakeFileSystem) {
			fs.WriteFileString("/var/vcap/monit/stopped", "") //nolint:errcheck
		},
	} {
		t.Run(name, func(t *testing.T) {
			fs, specService, supervisor := recoveryFixture(t, "old-boot", true)
			setup(fs)
			startHooks, err := recoverJobs(fs, boshdirs.NewProvider("/var/vcap"), specService, "/var/vcap/bosh/spec.json", bootIDPath, supervisor, boshlog.NewLogger(boshlog.LevelNone))
			if err != nil {
				t.Fatal(err)
			}
			if startHooks != nil || supervisor.deferStart == nil || *supervisor.deferStart {
				t.Fatalf("hooks scheduled=%v deferStart=%v", startHooks != nil, supervisor.deferStart)
			}
			if supervisor.monitStarts != 0 {
				t.Fatal("Monit jobs were started without a reboot or despite a Director stop")
			}
		})
	}
}

func TestRecoveryOnAFreshVMOnlyRecordsTheBootID(t *testing.T) {
	fs, specService, supervisor := recoveryFixture(t, "old-boot", false)
	startHooks, err := recoverJobs(fs, boshdirs.NewProvider("/var/vcap"), specService, "/var/vcap/bosh/spec.json", bootIDPath, supervisor, boshlog.NewLogger(boshlog.LevelNone))
	if err != nil {
		t.Fatal(err)
	}
	if startHooks != nil || supervisor.deferStart != nil || supervisor.monitStarts != 0 {
		t.Fatal("a VM without a committed spec must not recover, start Monit jobs or run hooks")
	}
	if got, err := fs.ReadFileString("/var/vcap/data/bosh-agent/boot-id"); err != nil || got != "new-boot" {
		t.Fatalf("boot ID not recorded: %q %v", got, err)
	}
}

// Monit 5.2.5 keeps a bosh-job-ctl (monit) stop across a reboot, but local
// stops are cleared at boot, so the agent starts Monit's jobs again.
func TestRecoveryAfterRebootStartsMonitJobs(t *testing.T) {
	fs, specService, supervisor := recoveryFixture(t, "old-boot", true)
	if _, err := recoverJobs(fs, boshdirs.NewProvider("/var/vcap"), specService, "/var/vcap/bosh/spec.json", bootIDPath, supervisor, boshlog.NewLogger(boshlog.LevelNone)); err != nil {
		t.Fatal(err)
	}
	if supervisor.monitStarts != 1 {
		t.Fatalf("Monit jobs started %d times after a reboot, want 1", supervisor.monitStarts)
	}
}

func TestRecoveryAfterRebootContinuesWhenMonitJobsFailToStart(t *testing.T) {
	fs, specService, supervisor := recoveryFixture(t, "old-boot", true)
	supervisor.monitStartErr = errors.New("monit unavailable")
	startHooks, err := recoverJobs(fs, boshdirs.NewProvider("/var/vcap"), specService, "/var/vcap/bosh/spec.json", bootIDPath, supervisor, boshlog.NewLogger(boshlog.LevelNone))
	if err != nil {
		t.Fatalf("a Monit start failure must not fail agent startup: %v", err)
	}
	if supervisor.monitStarts != 1 || startHooks == nil {
		t.Fatalf("monitStarts=%d hooks scheduled=%v", supervisor.monitStarts, startHooks != nil)
	}
}

func TestRecoveryAfterRebootContinuesWhenSystemdJobsFailToRecover(t *testing.T) {
	fs, specService, supervisor := recoveryFixture(t, "old-boot", true)
	supervisor.recoveryErr = errors.New("Reading config/bpm.yml for job db: no such file")
	logger := &loggerfakes.FakeLogger{}
	startHooks, err := recoverJobs(fs, boshdirs.NewProvider("/var/vcap"), specService, "/var/vcap/bosh/spec.json", bootIDPath, supervisor, logger)
	if err != nil {
		t.Fatalf("a systemd recovery failure must not fail agent startup: %v", err)
	}
	if startHooks == nil {
		t.Fatal("systemd recovery failure prevented reboot hooks from being scheduled")
	}
	if logger.ErrorCallCount() != 1 {
		t.Fatalf("logged systemd recovery failure %d times, want 1", logger.ErrorCallCount())
	}
	_, message, args := logger.ErrorArgsForCall(0)
	if !strings.Contains(message, "Recovering systemd jobs") || len(args) != 1 || args[0] != supervisor.recoveryErr {
		t.Fatalf("logged message %q with args %v does not include systemd recovery failure", message, args)
	}
}
