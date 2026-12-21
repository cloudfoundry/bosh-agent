//go:build !windows

package jobsupervisor

import (
	"strings"
	"testing"

	"github.com/cloudfoundry/bosh-agent/v2/agent/applier/models"
	boshdir "github.com/cloudfoundry/bosh-agent/v2/settings/directories"
	boshlog "github.com/cloudfoundry/bosh-utils/logger"
	fakesys "github.com/cloudfoundry/bosh-utils/system/fakes"
)

func TestSystemdSupervisorGeneratesUnitsFromBPMConfig(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	runner := fakesys.NewFakeCmdRunner()
	runner.AddCmdResult("systemctl daemon-reload", fakesys.FakeCmdResult{Sticky: true})
	configPath := "/jobs/api/config/bpm.yml"
	if err := fs.WriteFileString(configPath, `processes:
- name: api
  executable: /package/api
  ready_timeout: 2m
- name: check
  executable: /package/check
  restarts_on_exit: [api]
`); err != nil {
		t.Fatal(err)
	}

	supervisor := NewSystemdJobSupervisor(fs, runner, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap"))
	configurer, ok := supervisor.(interface {
		ConfigureBPMJob(string, int, string, []string) error
	})
	if !ok {
		t.Fatal("systemd supervisor does not accept explicit BPM job configuration")
	}
	if err := configurer.ConfigureBPMJob("api", 0, configPath, nil); err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Reload(); err != nil {
		t.Fatal(err)
	}

	apiUnit := "/run/systemd/system/" + systemdUnitName("api", "api")
	contents, err := fs.ReadFileString(apiUnit)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"TimeoutStartSec=2m", "PartOf=" + systemdUnitName("api", "check")} {
		if !strings.Contains(contents, expected) {
			t.Errorf("unit missing %q:\n%s", expected, contents)
		}
	}
	target, err := fs.ReadFileString("/run/systemd/system/bosh-jobs.target")
	if err != nil || !strings.Contains(target, "Wants="+systemdUnitName("api", "api")) {
		t.Fatalf("group target missing generated unit: %q, err=%v", target, err)
	}
	inventory, err := fs.ReadFileString("/var/vcap/data/bosh-agent/systemd-units.json")
	if err != nil || !strings.Contains(inventory, `"job":"api"`) || !strings.Contains(inventory, `"process":"api"`) {
		t.Fatalf("persisted inventory did not retain process identity: %q, err=%v", inventory, err)
	}
}

func TestSystemdSupervisorRecoveryDoesNotReloadOrRestartExistingUnits(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	runner := fakesys.NewFakeCmdRunner()
	config := "/var/vcap/jobs/api/config/bpm.yml"
	if err := fs.WriteFileString(config, "processes:\n- name: web\n"); err != nil {
		t.Fatal(err)
	}
	unit := systemdUnitName("api", "web")
	if err := fs.MkdirAll("/run/systemd/system", 0755); err != nil {
		t.Fatal(err)
	}
	if err := fs.WriteFileString("/run/systemd/system/"+unit, "unit"); err != nil {
		t.Fatal(err)
	}
	fs.SetGlob("/run/systemd/system/bosh-job-*.service", []string{"/run/systemd/system/" + unit})
	inventory := `{"` + unit + `":{"job":"api","process":"web"}}`
	if err := fs.WriteFileString("/var/vcap/data/bosh-agent/systemd-units.json", inventory); err != nil {
		t.Fatal(err)
	}
	if err := fs.WriteFileString("/var/vcap/data/bosh-agent/systemd-units-loaded.json", inventory); err != nil {
		t.Fatal(err)
	}
	legacyJobs := map[string]bpmJobRegistration{"api": {config: bpmConfig{Processes: []bpmProcess{{Name: "web"}}}}}
	if err := fs.WriteFileString("/var/vcap/data/bosh-agent/systemd-config-loaded.sha256", configurationDigest(legacyJobs)); err != nil {
		t.Fatal(err)
	}
	supervisor := NewSystemdJobSupervisor(fs, runner, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap"))
	if err := supervisor.(interface {
		RecoverBPMJobs([]models.Job, bool) error
	}).RecoverBPMJobs([]models.Job{{Name: "api", Supervisor: "bpm", SchemaVersion: "2.0"}}, false); err != nil {
		t.Fatal(err)
	}
	if len(runner.RunCommands) != 0 {
		t.Fatalf("agent restart ran systemctl commands: %#v", runner.RunCommands)
	}
	if got := supervisor.Status(); got != "failing" {
		t.Fatalf("empty systemd output must not report healthy after recovery, got %q", got)
	}
}

func TestSystemdSupervisorRecoveryReloadsChangedUnitContentsWithSameInventory(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	runner := fakesys.NewFakeCmdRunner()
	config := "/var/vcap/jobs/api/config/bpm.yml"
	if err := fs.WriteFileString(config, "processes:\n- name: web\n  ready_timeout: 2m\n"); err != nil {
		t.Fatal(err)
	}
	supervisor := NewSystemdJobSupervisor(fs, runner, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap"))
	recoverer := supervisor.(interface {
		RecoverBPMJobs([]models.Job, bool) error
	})
	jobs := []models.Job{{Name: "api", Supervisor: "bpm", SchemaVersion: "2.0"}}
	if err := recoverer.RecoverBPMJobs(jobs, false); err != nil {
		t.Fatal(err)
	}
	if err := fs.WriteFileString(config, "processes:\n- name: web\n  ready_timeout: 3m\n"); err != nil {
		t.Fatal(err)
	}
	if err := recoverer.RecoverBPMJobs(jobs, false); err != nil {
		t.Fatal(err)
	}
	reloads := 0
	for _, command := range runner.RunCommands {
		if strings.Join(command, " ") == "systemctl daemon-reload" {
			reloads++
		}
	}
	if reloads < 3 {
		t.Fatalf("changed unit contents were not reloaded; daemon-reload count = %d", reloads)
	}
}

func TestSystemdSupervisorRecoveryReloadsChangedShutdownSignalWithSameInventory(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	runner := fakesys.NewFakeCmdRunner()
	config := "/var/vcap/jobs/api/config/bpm.yml"
	if err := fs.WriteFileString(config, "processes:\n- name: web\n  shutdown_signal: TERM\n"); err != nil {
		t.Fatal(err)
	}
	supervisor := NewSystemdJobSupervisor(fs, runner, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap"))
	recoverer := supervisor.(interface {
		RecoverBPMJobs([]models.Job, bool) error
	})
	jobs := []models.Job{{Name: "api", Supervisor: "bpm", SchemaVersion: "2.0"}}
	if err := recoverer.RecoverBPMJobs(jobs, false); err != nil {
		t.Fatal(err)
	}
	if err := fs.WriteFileString(config, "processes:\n- name: web\n  shutdown_signal: INT\n"); err != nil {
		t.Fatal(err)
	}
	if err := recoverer.RecoverBPMJobs(jobs, false); err != nil {
		t.Fatal(err)
	}
	reloads := 0
	for _, command := range runner.RunCommands {
		if strings.Join(command, " ") == "systemctl daemon-reload" {
			reloads++
		}
	}
	if reloads < 3 {
		t.Fatalf("changed unit contents were not reloaded; daemon-reload count = %d", reloads)
	}
}

func TestSystemdSupervisorRecoveryReloadsInventoryNotConfirmedByDaemonReload(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	runner := fakesys.NewFakeCmdRunner()
	config := "/var/vcap/jobs/api/config/bpm.yml"
	if err := fs.WriteFileString(config, "processes:\n- name: web\n"); err != nil {
		t.Fatal(err)
	}
	unit := systemdUnitName("api", "web")
	if err := fs.MkdirAll("/run/systemd/system", 0755); err != nil {
		t.Fatal(err)
	}
	if err := fs.WriteFileString("/run/systemd/system/"+unit, "unit"); err != nil {
		t.Fatal(err)
	}
	inventory := `{"` + unit + `":{"job":"api","process":"web"}}`
	if err := fs.WriteFileString("/var/vcap/data/bosh-agent/systemd-units.json", inventory); err != nil {
		t.Fatal(err)
	}
	supervisor := NewSystemdJobSupervisor(fs, runner, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap"))
	if err := supervisor.(interface {
		RecoverBPMJobs([]models.Job, bool) error
	}).RecoverBPMJobs([]models.Job{{Name: "api", Supervisor: "bpm", SchemaVersion: "2.0"}}, false); err != nil {
		t.Fatal(err)
	}
	foundReload := false
	for _, command := range runner.RunCommands {
		if strings.Join(command, " ") == "systemctl daemon-reload" {
			foundReload = true
		}
	}
	if !foundReload {
		t.Fatalf("recovery skipped unconfirmed daemon-reload: %#v", runner.RunCommands)
	}
}

func TestSystemdSupervisorRecoveryStartsJobsWhenUnitsAreMissingWithoutARebootSequence(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	runner := fakesys.NewFakeCmdRunner()
	config := "/var/vcap/jobs/api/config/bpm.yml"
	if err := fs.WriteFileString(config, "processes:\n- name: web\n"); err != nil {
		t.Fatal(err)
	}
	supervisor := NewSystemdJobSupervisor(fs, runner, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap"))
	if err := supervisor.(interface {
		RecoverBPMJobs([]models.Job, bool) error
	}).RecoverBPMJobs([]models.Job{{Name: "api", Supervisor: "bpm", SchemaVersion: "2.0"}}, false); err != nil {
		t.Fatal(err)
	}
	foundStart := false
	for _, command := range runner.RunCommands {
		if strings.Join(command, " ") == "systemctl start --no-block bosh-jobs.target" {
			foundStart = true
		}
	}
	if !foundStart {
		t.Fatalf("reboot recovery did not start the target: %#v", runner.RunCommands)
	}
}

func TestSystemdSupervisorReportsFailingWhenRecoveryCannotReadAJobConfig(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	runner := fakesys.NewFakeCmdRunner()
	supervisor := NewSystemdJobSupervisor(fs, runner, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap"))
	recoverer := supervisor.(interface {
		RecoverBPMJobs([]models.Job, bool) error
	})
	if err := recoverer.RecoverBPMJobs([]models.Job{{Name: "db", Supervisor: "bpm", SchemaVersion: "2.0"}}, false); err == nil {
		t.Fatal("recovery unexpectedly succeeded without db's BPM config")
	}
	if got := supervisor.Status(); got != "failing" {
		t.Fatalf("status after recovery failure = %q, want failing", got)
	}
}

func TestSystemdSupervisorApplyReplacesPartialRecoveryConfiguration(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	if err := fs.WriteFileString("/var/vcap/jobs/api/config/bpm.yml", "processes:\n- name: web\n"); err != nil {
		t.Fatal(err)
	}
	runner := fakesys.NewFakeCmdRunner()
	supervisor := NewSystemdJobSupervisor(fs, runner, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap"))
	recoverer := supervisor.(interface {
		RecoverBPMJobs([]models.Job, bool) error
	})
	if err := recoverer.RecoverBPMJobs([]models.Job{
		{Name: "api", Supervisor: "bpm", SchemaVersion: "2.0"},
		{Name: "db", Supervisor: "bpm", SchemaVersion: "2.0"},
	}, true); err == nil {
		t.Fatal("recovery unexpectedly succeeded without db's BPM config")
	}
	supervisor.(interface{ BeginJobConfiguration() }).BeginJobConfiguration()
	if got := len(supervisor.(*systemdJobSupervisor).jobs); got != 1 {
		t.Fatalf("apply discarded %d installed BPM jobs before configuration succeeded", 1-got)
	}
	if got := len(supervisor.(*systemdJobSupervisor).stagedJobs); got != 0 {
		t.Fatalf("new configuration stage has %d partial jobs, want none", got)
	}
}

func TestSystemdSupervisorRecoveryHonorsDirectorStopIntent(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	runner := fakesys.NewFakeCmdRunner()
	config := "/var/vcap/jobs/api/config/bpm.yml"
	if err := fs.WriteFileString(config, "processes:\n- name: web\n"); err != nil {
		t.Fatal(err)
	}
	if err := fs.WriteFileString("/var/vcap/data/bosh-agent/systemd-stopped", "stopped"); err != nil {
		t.Fatal(err)
	}
	supervisor := NewSystemdJobSupervisor(fs, runner, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap"))
	if err := supervisor.(interface {
		RecoverBPMJobs([]models.Job, bool) error
	}).RecoverBPMJobs([]models.Job{{Name: "api", Supervisor: "bpm", SchemaVersion: "2.0"}}, false); err != nil {
		t.Fatal(err)
	}
	for _, command := range runner.RunCommands {
		if strings.Contains(strings.Join(command, " "), " start ") {
			t.Fatalf("recovery started jobs despite Director stop intent: %#v", runner.RunCommands)
		}
	}
}

func TestSystemdSupervisorStartsTargetWithoutBlocking(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	runner := fakesys.NewFakeCmdRunner()
	runner.AddCmdResult("systemctl daemon-reload", fakesys.FakeCmdResult{Sticky: true})
	configPath := "/jobs/api/config/bpm.yml"
	if err := fs.WriteFileString(configPath, "processes:\n- name: api\n"); err != nil {
		t.Fatal(err)
	}
	supervisor := NewSystemdJobSupervisor(fs, runner, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap"))
	if err := supervisor.AddJob("api", 0, configPath); err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Reload(); err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Start(); err != nil {
		t.Fatal(err)
	}
	for _, command := range runner.RunCommands {
		if strings.Join(command, " ") == "systemctl start --no-block bosh-jobs.target" {
			return
		}
	}
	t.Fatalf("target start was not non-blocking; commands: %#v", runner.RunCommands)
}

func TestSystemdSupervisorClearsStopIntentBeforeStarting(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	runner := fakesys.NewFakeCmdRunner()
	runner.AddCmdResult("systemctl daemon-reload", fakesys.FakeCmdResult{Sticky: true})
	if err := fs.WriteFileString("/var/vcap/data/bosh-agent/systemd-stopped", "stopped"); err != nil {
		t.Fatal(err)
	}
	config := "/jobs/api/config/bpm.yml"
	if err := fs.WriteFileString(config, "processes:\n- name: web\n"); err != nil {
		t.Fatal(err)
	}
	supervisor := NewSystemdJobSupervisor(fs, runner, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap"))
	if err := supervisor.AddJob("api", 0, config); err != nil {
		t.Fatal(err)
	}
	clearedBeforeStart := false
	runner.SetCmdCallback("systemctl start --no-block bosh-jobs.target", func() {
		clearedBeforeStart = !fs.FileExists("/var/vcap/data/bosh-agent/systemd-stopped")
	})
	if err := supervisor.Start(); err != nil {
		t.Fatal(err)
	}
	if !clearedBeforeStart {
		t.Fatal("Director stop intent remained set when the start request was issued")
	}
}

func TestSystemdSupervisorStopsRemovedUnitsBeforeRemovingThem(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	runner := fakesys.NewFakeCmdRunner()
	supervisor := NewSystemdJobSupervisor(fs, runner, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap"))
	unit := systemdUnitName("api", "web")
	if err := fs.MkdirAll("/run/systemd/system", 0755); err != nil {
		t.Fatal(err)
	}
	if err := fs.WriteFileString("/run/systemd/system/"+unit, "unit"); err != nil {
		t.Fatal(err)
	}
	if err := fs.MkdirAll("/var/vcap/data/bosh-agent", 0755); err != nil {
		t.Fatal(err)
	}
	if err := fs.WriteFileString("/var/vcap/data/bosh-agent/systemd-units.json", `{"`+unit+`":{"job":"api","process":"web"}}`); err != nil {
		t.Fatal(err)
	}
	checkedBeforeRemoval := false
	runner.SetCmdCallback("systemctl stop --job-mode=ignore-dependencies "+unit, func() {
		checkedBeforeRemoval = fs.FileExists("/run/systemd/system/" + unit)
	})
	removeAllJobsThenReconfigure(t, supervisor, fs, runner, "/run/systemd/system/"+unit)
	if !checkedBeforeRemoval || fs.FileExists("/run/systemd/system/"+unit) {
		t.Fatal("unit file was not stopped before removal")
	}
}

// removeAllJobsThenReconfigure mirrors an apply that drops every job: Apply's
// RemoveAllJobs and Reload leave installed units alone, and the Reload after
// the start action's (empty) job configuration removes them.
func removeAllJobsThenReconfigure(t *testing.T, supervisor JobSupervisor, fs *fakesys.FakeFileSystem, runner *fakesys.FakeCmdRunner, unitPath string) {
	t.Helper()
	if err := supervisor.RemoveAllJobs(); err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Reload(); err != nil {
		t.Fatal(err)
	}
	if !fs.FileExists(unitPath) || len(runner.RunCommands) != 0 {
		t.Fatalf("apply's RemoveAllJobs and Reload touched installed units: %#v", runner.RunCommands)
	}
	supervisor.(interface{ BeginJobConfiguration() }).BeginJobConfiguration()
	if err := supervisor.Reload(); err != nil {
		t.Fatal(err)
	}
}

func TestSystemdSupervisorRemovesOrphanedGeneratedUnitsWithoutInventory(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	runner := fakesys.NewFakeCmdRunner()
	supervisor := NewSystemdJobSupervisor(fs, runner, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap"))
	unit := systemdUnitName("api", "web")
	if err := fs.MkdirAll("/run/systemd/system", 0755); err != nil {
		t.Fatal(err)
	}
	if err := fs.WriteFileString("/run/systemd/system/"+unit, "unit"); err != nil {
		t.Fatal(err)
	}
	fs.SetGlob("/run/systemd/system/bosh-job-*.service", []string{"/run/systemd/system/" + unit})
	checkedBeforeRemoval := false
	runner.SetCmdCallback("systemctl stop --job-mode=ignore-dependencies "+unit, func() {
		checkedBeforeRemoval = fs.FileExists("/run/systemd/system/" + unit)
	})
	removeAllJobsThenReconfigure(t, supervisor, fs, runner, "/run/systemd/system/"+unit)
	if !checkedBeforeRemoval || fs.FileExists("/run/systemd/system/"+unit) {
		t.Fatalf("orphaned generated unit was not stopped and removed (checked=%v, exists=%v, commands=%#v)", checkedBeforeRemoval, fs.FileExists("/run/systemd/system/"+unit), runner.RunCommands)
	}
}

func TestSystemdSupervisorStopsStaleUnitsBeforeRemovingThem(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	runner := fakesys.NewFakeCmdRunner()
	runner.AddCmdResult("systemctl daemon-reload", fakesys.FakeCmdResult{Sticky: true})
	supervisor := NewSystemdJobSupervisor(fs, runner, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap"))
	oldUnit := systemdUnitName("old", "web")
	runner.AddCmdResult("systemctl show -p LoadState --value "+oldUnit, fakesys.FakeCmdResult{Stdout: "loaded\n", Sticky: true})
	if err := fs.MkdirAll("/run/systemd/system", 0755); err != nil {
		t.Fatal(err)
	}
	if err := fs.WriteFileString("/run/systemd/system/"+oldUnit, "old unit"); err != nil {
		t.Fatal(err)
	}
	fs.SetGlob("/run/systemd/system/bosh-job-*.service", []string{"/run/systemd/system/" + oldUnit})
	if err := fs.WriteFileString("/var/vcap/data/bosh-agent/systemd-units.json", `{"`+oldUnit+`":{"job":"old","process":"web"}}`); err != nil {
		t.Fatal(err)
	}
	config := "/jobs/new/config/bpm.yml"
	if err := fs.WriteFileString(config, "processes:\n- name: api\n"); err != nil {
		t.Fatal(err)
	}
	if err := supervisor.AddJob("new", 0, config); err != nil {
		t.Fatal(err)
	}
	checkedBeforeRemoval := false
	runner.SetCmdCallback("systemctl stop --job-mode=ignore-dependencies "+oldUnit, func() {
		checkedBeforeRemoval = fs.FileExists("/run/systemd/system/" + oldUnit)
	})
	if err := supervisor.Reload(); err != nil {
		t.Fatal(err)
	}
	if !checkedBeforeRemoval || fs.FileExists("/run/systemd/system/"+oldUnit) {
		t.Fatal("stale unit was not stopped before its file was removed")
	}
}

func TestSystemdSupervisorUsesStemcellBPMBinaryFallback(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	supervisor := NewSystemdJobSupervisor(fs, fakesys.NewFakeCmdRunner(), boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap")).(*systemdJobSupervisor)
	if got := supervisor.bpmPath(); got != "/usr/bin/bpm" {
		t.Fatalf("stemcell BPM path = %q, want /usr/bin/bpm", got)
	}
	deployed := "/var/vcap/jobs/bpm/bin/bpm"
	if err := fs.WriteFileString(deployed, "bpm"); err != nil {
		t.Fatal(err)
	}
	if got := supervisor.bpmPath(); got != deployed {
		t.Fatalf("deployed BPM path = %q, want %q", got, deployed)
	}
}

func TestSystemdSupervisorReportsRestartObservedBetweenPolls(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	runner := fakesys.NewFakeCmdRunner()
	config := "/jobs/api/config/bpm.yml"
	if err := fs.WriteFileString(config, "processes:\n- name: web\n"); err != nil {
		t.Fatal(err)
	}
	supervisor := NewSystemdJobSupervisor(fs, runner, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap"))
	if err := supervisor.AddJob("api", 0, config); err != nil {
		t.Fatal(err)
	}
	unit := systemdUnitName("api", "web")
	command := "systemctl show -p Id -p ActiveState -p SubState -p Job -p NRestarts -p MainPID " + unit
	for _, count := range []string{"0", "1", "1"} {
		runner.AddCmdResult(command, fakesys.FakeCmdResult{Stdout: "Id=" + unit + "\nActiveState=active\nSubState=running\nJob=\nNRestarts=" + count + "\n"})
	}
	runner.AddCmdResult(command, fakesys.FakeCmdResult{Stdout: "Id=" + unit + "\nActiveState=active\nSubState=running\nJob=\nNRestarts=0\n"})
	if got := supervisor.Status(); got != "running" {
		t.Fatalf("initial active process status = %q", got)
	}
	if got := supervisor.Status(); got != "failing" {
		t.Fatalf("restart between polls was not reported: %q", got)
	}
	if got := supervisor.Status(); got != "running" {
		t.Fatalf("recovered active process status = %q", got)
	}
	if got := supervisor.Status(); got != "running" {
		t.Fatalf("status after systemd restart counter reset = %q, want running", got)
	}
}

func TestSystemdSupervisorStopStopsDependentJobsBeforeDependencies(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	runner := fakesys.NewFakeCmdRunner()
	dbConfig := "/jobs/db/config/bpm.yml"
	webConfig := "/jobs/web/config/bpm.yml"
	if err := fs.WriteFileString(dbConfig, "processes:\n- name: db\n"); err != nil {
		t.Fatal(err)
	}
	supervisor := NewSystemdJobSupervisor(fs, runner, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap"))
	if err := supervisor.AddJob("db", 0, dbConfig); err != nil {
		t.Fatal(err)
	}
	configurer := supervisor.(interface {
		ConfigureBPMJob(string, int, string, []string) error
	})
	if err := fs.WriteFileString(webConfig, "processes:\n- name: server\n"); err != nil {
		t.Fatal(err)
	}
	if err := configurer.ConfigureBPMJob("web", 0, webConfig, []string{"db"}); err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Stop(); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"systemctl stop bosh-job-web.server.service",
		"systemctl stop bosh-job-db.db.service",
		"systemctl stop bosh-jobs.target",
	}
	var got []string
	for _, command := range runner.RunCommands {
		if strings.HasPrefix(strings.Join(command, " "), "systemctl stop ") {
			got = append(got, strings.Join(command, " "))
		}
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("Stop() commands = %q, want %q", got, want)
	}
}

func TestSystemdSupervisorStopClearsFailedStateOfKilledUnits(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	runner := fakesys.NewFakeCmdRunner()
	config := "/jobs/web/config/bpm.yml"
	if err := fs.WriteFileString(config, "processes:\n- name: server\n"); err != nil {
		t.Fatal(err)
	}
	supervisor := NewSystemdJobSupervisor(fs, runner, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap"))
	if err := supervisor.AddJob("web", 0, config); err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Stop(); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, command := range runner.RunCommands {
		line := strings.Join(command, " ")
		if strings.HasPrefix(line, "systemctl stop ") || strings.HasPrefix(line, "systemctl reset-failed") {
			got = append(got, line)
		}
	}
	want := []string{
		"systemctl stop bosh-job-web.server.service",
		"systemctl stop bosh-jobs.target",
		"systemctl reset-failed bosh-job-web.server.service bosh-jobs.target",
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("Stop() commands = %q, want %q", got, want)
	}
}

func TestSystemdSupervisorProcessQueryDoesNotConsumeRestartFailure(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	runner := fakesys.NewFakeCmdRunner()
	config := "/jobs/api/config/bpm.yml"
	if err := fs.WriteFileString(config, "processes:\n- name: web\n"); err != nil {
		t.Fatal(err)
	}
	supervisor := NewSystemdJobSupervisor(fs, runner, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap"))
	if err := supervisor.AddJob("api", 0, config); err != nil {
		t.Fatal(err)
	}
	unit := systemdUnitName("api", "web")
	command := "systemctl show -p Id -p ActiveState -p SubState -p Job -p NRestarts -p MainPID " + unit
	for _, count := range []string{"0", "1", "1"} {
		runner.AddCmdResult(command, fakesys.FakeCmdResult{Stdout: "Id=" + unit + "\nActiveState=active\nSubState=running\nJob=\nNRestarts=" + count + "\n"})
	}
	if got := supervisor.Status(); got != "running" {
		t.Fatalf("initial status = %q", got)
	}
	if _, err := supervisor.Processes(); err != nil {
		t.Fatal(err)
	}
	if got := supervisor.Status(); got != "failing" {
		t.Fatalf("Status after Processes observed a restart = %q, want failing", got)
	}
}

func TestSystemdSupervisorLifecycleStatus(t *testing.T) {
	for _, test := range []struct {
		name, active, sub, job, jobs, stopIntent, want string
	}{
		{name: "fresh start", active: "activating", sub: "start", want: "starting"},
		{name: "running", active: "active", sub: "running", want: "running"},
		{name: "crash retry", active: "activating", sub: "auto-restart", want: "failing"},
		{name: "crash loop", active: "failed", sub: "failed", want: "failing"},
		{name: "readiness timeout retry", active: "activating", sub: "auto-restart", want: "failing"},
		{name: "director stopped", active: "inactive", sub: "dead", stopIntent: "stopped", want: "stopped"},
		{name: "queued start", active: "inactive", sub: "dead", job: "7", jobs: "7 bosh-job-api.web.service start waiting", want: "starting"},
		{name: "queued stop", active: "inactive", sub: "dead", job: "8", jobs: "8 bosh-job-api.web.service stop waiting", want: "failing"},
		{name: "inactive failure takes precedence over another starting unit", active: "inactive", sub: "dead", want: "failing"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fs := fakesys.NewFakeFileSystem()
			runner := fakesys.NewFakeCmdRunner()
			config := "/jobs/api/config/bpm.yml"
			if err := fs.WriteFileString(config, "processes:\n- name: web\n"); err != nil {
				t.Fatal(err)
			}
			if test.stopIntent != "" {
				if err := fs.WriteFileString("/var/vcap/data/bosh-agent/systemd-stopped", test.stopIntent); err != nil {
					t.Fatal(err)
				}
			}
			supervisor := NewSystemdJobSupervisor(fs, runner, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap"))
			if err := supervisor.AddJob("api", 0, config); err != nil {
				t.Fatal(err)
			}
			unit := systemdUnitName("api", "web")
			show := "systemctl show -p Id -p ActiveState -p SubState -p Job -p NRestarts -p MainPID " + unit
			runner.AddCmdResult(show, fakesys.FakeCmdResult{Stdout: "Id=" + unit + "\nActiveState=" + test.active + "\nSubState=" + test.sub + "\nJob=" + test.job + "\nNRestarts=0\n"})
			runner.AddCmdResult("systemctl list-jobs --no-legend --plain", fakesys.FakeCmdResult{Stdout: test.jobs})
			if got := supervisor.Status(); got != test.want {
				t.Fatalf("Status() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestSystemdSupervisorStatusAggregatesEveryUnit(t *testing.T) {
	type unitState struct{ active, sub string }
	starting := unitState{"activating", "start"}
	failed := unitState{"failed", "failed"}
	retrying := unitState{"activating", "auto-restart"}
	running := unitState{"active", "running"}
	stopped := unitState{"inactive", "dead"}
	inactive := unitState{"inactive", "dead"}
	for _, test := range []struct {
		name       string
		a, b       unitState
		stopIntent bool
		want       string
	}{
		{name: "starting then failed", a: starting, b: failed, want: "failing"},
		{name: "failed then starting", a: failed, b: starting, want: "failing"},
		{name: "starting then retrying", a: starting, b: retrying, want: "failing"},
		{name: "retrying then starting", a: retrying, b: starting, want: "failing"},
		{name: "starting then running", a: starting, b: running, want: "starting"},
		{name: "running then starting", a: running, b: starting, want: "starting"},
		{name: "inactive failure then starting", a: inactive, b: starting, want: "failing"},
		{name: "starting then inactive failure", a: starting, b: inactive, want: "failing"},
		{name: "starting then stopped", a: starting, b: stopped, stopIntent: true, want: "starting"},
		{name: "stopped then starting", a: stopped, b: starting, stopIntent: true, want: "starting"},
		{name: "stopped then failed", a: stopped, b: failed, stopIntent: true, want: "failing"},
		{name: "failed then stopped", a: failed, b: stopped, stopIntent: true, want: "failing"},
		{name: "both stopped", a: stopped, b: stopped, stopIntent: true, want: "stopped"},
		{name: "both running", a: running, b: running, want: "running"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fs := fakesys.NewFakeFileSystem()
			runner := fakesys.NewFakeCmdRunner()
			config := "/jobs/api/config/bpm.yml"
			if err := fs.WriteFileString(config, "processes:\n- name: a\n- name: b\n"); err != nil {
				t.Fatal(err)
			}
			if test.stopIntent {
				if err := fs.WriteFileString("/var/vcap/data/bosh-agent/systemd-stopped", "stopped"); err != nil {
					t.Fatal(err)
				}
			}
			supervisor := NewSystemdJobSupervisor(fs, runner, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap"))
			if err := supervisor.AddJob("api", 0, config); err != nil {
				t.Fatal(err)
			}
			unitA, unitB := systemdUnitName("api", "a"), systemdUnitName("api", "b")
			show := "systemctl show -p Id -p ActiveState -p SubState -p Job -p NRestarts -p MainPID " + unitA + " " + unitB
			stdout := "Id=" + unitA + "\nActiveState=" + test.a.active + "\nSubState=" + test.a.sub + "\nJob=\nNRestarts=0\n\n" +
				"Id=" + unitB + "\nActiveState=" + test.b.active + "\nSubState=" + test.b.sub + "\nJob=\nNRestarts=0\n"
			runner.AddCmdResult(show, fakesys.FakeCmdResult{Stdout: stdout})
			if got := supervisor.Status(); got != test.want {
				t.Fatalf("Status() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestSystemdSupervisorReloadOrdersOnlyAfterSystemdJobs(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	runner := fakesys.NewFakeCmdRunner()
	runner.AddCmdResult("systemctl daemon-reload", fakesys.FakeCmdResult{Sticky: true})
	for _, job := range []string{"director", "postgres"} {
		if err := fs.WriteFileString("/jobs/"+job+"/config/bpm.yml", "processes:\n- name: web\n"); err != nil {
			t.Fatal(err)
		}
	}
	supervisor := NewSystemdJobSupervisor(fs, runner, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap")).(*systemdJobSupervisor)
	if err := supervisor.ConfigureBPMJob("director", 0, "/jobs/director/config/bpm.yml", []string{"nats", "postgres", "absent"}); err != nil {
		t.Fatal(err)
	}
	if err := supervisor.ConfigureBPMJob("postgres", 1, "/jobs/postgres/config/bpm.yml", nil); err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Reload(); err != nil {
		t.Fatal(err)
	}
	contents, err := fs.ReadFileString("/run/systemd/system/" + systemdUnitName("director", "web"))
	if err != nil {
		t.Fatal(err)
	}
	var after []string
	for _, line := range strings.Split(contents, "\n") {
		if strings.HasPrefix(line, "After=") {
			after = append(after, line)
		}
	}
	if strings.Join(after, "|") != "After="+systemdUnitName("postgres", "web") {
		t.Fatalf("After= lines = %q, want only postgres's unit", after)
	}
}

func TestSystemdSupervisorReloadIgnoresStaleUnitsMissingFromSystemd(t *testing.T) {
	oldUnit := systemdUnitName("old", "web")
	fs := fakesys.NewFakeFileSystem()
	runner := fakesys.NewFakeCmdRunner()
	if err := fs.WriteFileString("/var/vcap/data/bosh-agent/systemd-units.json", `{"`+oldUnit+`":{"job":"old","process":"web"}}`); err != nil {
		t.Fatal(err)
	}
	config := "/jobs/new/config/bpm.yml"
	if err := fs.WriteFileString(config, "processes:\n- name: web\n"); err != nil {
		t.Fatal(err)
	}
	supervisor := NewSystemdJobSupervisor(fs, runner, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap"))
	if err := supervisor.AddJob("new", 0, config); err != nil {
		t.Fatal(err)
	}
	runner.AddCmdResult("systemctl show -p LoadState --value "+oldUnit, fakesys.FakeCmdResult{Stdout: "not-found\n"})
	if err := supervisor.Reload(); err != nil {
		t.Fatal(err)
	}
	for _, command := range runner.RunCommands {
		if strings.HasPrefix(strings.Join(command, " "), "systemctl stop ") {
			t.Fatalf("attempted to stop an absent stale unit: %q", command)
		}
	}
	if fs.FileExists("/run/systemd/system/" + oldUnit) {
		t.Fatal("stale unit file was not removed")
	}
}

func TestSystemdSupervisorReloadRejectsCycleBeforeWritingUnits(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	runner := fakesys.NewFakeCmdRunner()
	for _, job := range []string{"a", "b"} {
		if err := fs.WriteFileString("/jobs/"+job+"/config/bpm.yml", "processes:\n- name: web\n"); err != nil {
			t.Fatal(err)
		}
	}
	supervisor := NewSystemdJobSupervisor(fs, runner, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap")).(*systemdJobSupervisor)
	if err := supervisor.ConfigureBPMJob("a", 0, "/jobs/a/config/bpm.yml", []string{"b"}); err != nil {
		t.Fatal(err)
	}
	if err := supervisor.ConfigureBPMJob("b", 1, "/jobs/b/config/bpm.yml", []string{"a"}); err != nil {
		t.Fatal(err)
	}
	err := supervisor.Reload()
	if err == nil || !strings.Contains(err.Error(), "starts_after cycle: a -> b -> a") {
		t.Fatalf("Reload() error = %v, want the cycle named", err)
	}
	if fs.FileExists("/run/systemd/system/"+systemdUnitName("a", "web")) || fs.FileExists("/run/systemd/system/"+systemdJobsTarget) || len(runner.RunCommands) != 0 {
		t.Fatalf("a rejected cycle wrote units or ran systemctl: %#v", runner.RunCommands)
	}
}
