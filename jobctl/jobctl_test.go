package jobctl_test

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	boshsys "github.com/cloudfoundry/bosh-utils/system"
	fakesys "github.com/cloudfoundry/bosh-utils/system/fakes"

	"github.com/cloudfoundry/bosh-agent/v2/jobctl"
	"github.com/cloudfoundry/bosh-agent/v2/jobsupervisor"
	boshdir "github.com/cloudfoundry/bosh-agent/v2/settings/directories"
)

// scriptedRunner returns queued outputs per command line (the last repeats)
// and records every command.
type scriptedRunner struct {
	*fakesys.FakeCmdRunner
	mu       sync.Mutex
	outputs  map[string][]string
	errs     map[string]error
	commands []string
}

func newScriptedRunner() *scriptedRunner {
	return &scriptedRunner{FakeCmdRunner: fakesys.NewFakeCmdRunner(), outputs: map[string][]string{}, errs: map[string]error{}}
}

func (r *scriptedRunner) RunComplexCommandAsync(command boshsys.Command) (boshsys.Process, error) {
	r.mu.Lock()
	r.commands = append(r.commands, "drain "+strings.Join(append([]string{command.Name}, command.Args...), " "))
	r.mu.Unlock()
	return r.FakeCmdRunner.RunComplexCommandAsync(command)
}

func (r *scriptedRunner) on(command string, outputs ...string) { r.outputs[command] = outputs }

func (r *scriptedRunner) RunCommand(name string, args ...string) (string, string, int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	command := strings.Join(append([]string{name}, args...), " ")
	r.commands = append(r.commands, command)
	if err := r.errs[command]; err != nil {
		return "", err.Error(), 1, err
	}
	outputs := r.outputs[command]
	if len(outputs) == 0 {
		return "", "", 0, nil
	}
	out := outputs[0]
	if len(outputs) > 1 {
		r.outputs[command] = outputs[1:]
	}
	return out, "", 0, nil
}

func (r *scriptedRunner) ran(command string) bool {
	for _, c := range r.commands {
		if c == command {
			return true
		}
	}
	return false
}

const (
	apiUnit    = "bosh-job-api.web.service"
	apiChk     = "bosh-job-api.chk.service"
	workerUnit = "bosh-job-worker.web.service"
	showArgs   = "systemctl show -p Id -p ActiveState -p SubState -p Job -p NRestarts "
	monit      = "/var/vcap/bosh/bin/monit"
)

func setup(t *testing.T) (*fakesys.FakeFileSystem, *scriptedRunner, boshdir.Provider, jobctl.Controller) {
	t.Helper()
	fs := fakesys.NewFakeFileSystem()
	dirs := boshdir.NewProvider("/var/vcap")
	spec := `{"job":{"templates":[` +
		`{"name":"api","version":"1","schema_version":"2.0","supervisor":"bpm"},` +
		`{"name":"worker","version":"1","schema_version":"2.0","supervisor":"bpm"},` +
		`{"name":"db","version":"1"},` +
		`{"name":"errand","version":"1","schema_version":"2.0","supervisor":"none"}]},` +
		`"rendered_templates_archive":{"sha1":"s","blobstore_id":"b"}}`
	if err := fs.WriteFileString("/var/vcap/bosh/spec.json", spec); err != nil {
		t.Fatal(err)
	}
	inventory := fmt.Sprintf(`{%q:{"job":"api","process":"web"},%q:{"job":"api","process":"chk"},%q:{"job":"worker","process":"web"}}`, apiUnit, apiChk, workerUnit)
	if err := fs.WriteFileString("/var/vcap/data/bosh-agent/systemd-units.json", inventory); err != nil {
		t.Fatal(err)
	}
	if err := fs.WriteFileString("/var/vcap/jobs/db/monit", "check process postgres\n  with pidfile /x\n  group vcap\n"); err != nil {
		t.Fatal(err)
	}
	if err := fs.WriteFileString("/var/vcap/jobs/db/backup.monit", "check process \"pg-backup\" with pidfile /y\n  group vcap\ncheck file pg-conf with path /z\n"); err != nil {
		t.Fatal(err)
	}
	fs.SetGlob("/var/vcap/jobs/db/*.monit", []string{"/var/vcap/jobs/db/backup.monit"})
	runner := newScriptedRunner()
	return fs, runner, dirs, jobctl.New(fs, runner, dirs, time.Millisecond, time.Second)
}

func skipLinuxOnly(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("bosh-job-ctl is Linux-only")
	}
}

func localStops(t *testing.T, fs *fakesys.FakeFileSystem, dirs boshdir.Provider) []jobsupervisor.LocalStop {
	t.Helper()
	stops, err := jobsupervisor.ReadLocalStops(fs, dirs)
	if err != nil {
		t.Fatal(err)
	}
	return stops
}

func TestStopSystemdJobRecordsLocalStopAndStopsOnlyItsUnits(t *testing.T) {
	skipLinuxOnly(t)
	fs, runner, dirs, ctl := setup(t)
	if err := ctl.Run([]string{"stop", "api"}); err != nil {
		t.Fatal(err)
	}
	stops := localStops(t, fs, dirs)
	if len(stops) != 1 || stops[0].Job != "api" || strings.Join(stops[0].Processes, ",") != "api/chk,api/web" {
		t.Fatalf("local stop record = %#v", stops)
	}
	if strings.Join(runner.commands, "\n") != "systemctl stop "+apiChk+" "+apiUnit {
		t.Fatalf("stop ran %#v", runner.commands)
	}
}

func TestStartSystemdJobClearsLocalStopAndWaitsForFirstTry(t *testing.T) {
	skipLinuxOnly(t)
	fs, runner, dirs, ctl := setup(t)
	if err := jobsupervisor.WriteLocalStop(fs, dirs, jobsupervisor.LocalStop{Job: "api", Processes: []string{"api/web"}}); err != nil {
		t.Fatal(err)
	}
	units := apiChk + " " + apiUnit
	runner.on(showArgs+units,
		"Id="+apiChk+"\nActiveState=activating\nSubState=start\nJob=1\nNRestarts=0\n\nId="+apiUnit+"\nActiveState=inactive\nSubState=dead\nJob=2\nNRestarts=0\n",
		"Id="+apiChk+"\nActiveState=active\nSubState=running\nJob=\nNRestarts=0\n\nId="+apiUnit+"\nActiveState=active\nSubState=running\nJob=\nNRestarts=0\n",
	)
	if err := ctl.Run([]string{"start", "api"}); err != nil {
		t.Fatal(err)
	}
	if len(localStops(t, fs, dirs)) != 0 {
		t.Fatal("start left the local stop in place")
	}
	if !runner.ran("systemctl reset-failed "+units) || !runner.ran("systemctl start --no-block "+units) {
		t.Fatalf("start ran %#v", runner.commands)
	}
	for _, command := range runner.commands {
		if strings.Contains(command, workerUnit) || strings.Contains(command, "bosh-jobs.target") {
			t.Fatalf("start touched units outside the job: %q", command)
		}
	}
}

func TestStopSystemdProcessRecordsAndStopsOnlyThatProcess(t *testing.T) {
	skipLinuxOnly(t)
	fs, runner, dirs, ctl := setup(t)
	if err := ctl.Run([]string{"stop", "--process", "web", "api"}); err != nil {
		t.Fatal(err)
	}
	stops := localStops(t, fs, dirs)
	if len(stops) != 1 || stops[0].Job != "api" || strings.Join(stops[0].Processes, ",") != "api/web" {
		t.Fatalf("local stop record = %#v", stops)
	}
	if strings.Join(runner.commands, "\n") != "systemctl stop --job-mode=ignore-dependencies "+apiUnit {
		t.Fatalf("stop ran %#v", runner.commands)
	}
}

func TestStopSystemdCheckerDoesNotPropagateToItsTargets(t *testing.T) {
	skipLinuxOnly(t)
	_, runner, _, ctl := setup(t)
	if err := ctl.Run([]string{"stop", "-p", "chk", "api"}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(runner.commands, "\n") != "systemctl stop --job-mode=ignore-dependencies "+apiChk {
		t.Fatalf("checker stop propagated or selected the wrong unit: %#v", runner.commands)
	}
}

func TestStartSystemdProcessClearsOnlyThatProcessLocalStop(t *testing.T) {
	skipLinuxOnly(t)
	fs, runner, dirs, ctl := setup(t)
	if err := jobsupervisor.WriteLocalStop(fs, dirs, jobsupervisor.LocalStop{Job: "api", Processes: []string{"api/chk", "api/web"}}); err != nil {
		t.Fatal(err)
	}
	runner.on(showArgs+apiUnit, "Id="+apiUnit+"\nActiveState=active\nSubState=running\nJob=\nNRestarts=0\n")
	if err := ctl.Run([]string{"start", "-p", "web", "api"}); err != nil {
		t.Fatal(err)
	}
	stops := localStops(t, fs, dirs)
	if len(stops) != 1 || strings.Join(stops[0].Processes, ",") != "api/chk" {
		t.Fatalf("local stop record = %#v", stops)
	}
	if !runner.ran("systemctl start --no-block " + apiUnit) {
		t.Fatalf("start ran %#v", runner.commands)
	}
}

func TestProcessSelectionErrorListsJobProcesses(t *testing.T) {
	_, _, _, ctl := setup(t)
	err := ctl.Run([]string{"stop", "-p", "missing", "api"})
	if err == nil || !strings.Contains(err.Error(), "chk") || !strings.Contains(err.Error(), "web") {
		t.Fatalf("want available process names, got %v", err)
	}
}

func TestStopMonitProcessRecordsAndStopsOnlyThatService(t *testing.T) {
	skipLinuxOnly(t)
	fs, runner, dirs, ctl := setup(t)
	runner.on(monit+" summary", "Process 'postgres' not monitored\n")
	if err := ctl.Run([]string{"stop", "db", "-p", "postgres"}); err != nil {
		t.Fatal(err)
	}
	if !runner.ran(monit+" stop postgres") || runner.ran(monit+" stop pg-backup") || runner.ran(monit+" stop pg-conf") {
		t.Fatalf("stop ran %#v", runner.commands)
	}
	stops := localStops(t, fs, dirs)
	if len(stops) != 1 || strings.Join(stops[0].Processes, ",") != "postgres" {
		t.Fatalf("local stop record = %#v", stops)
	}
}

func drainCommand(job, change string) string {
	if runtime.GOOS == "windows" {
		return "powershell /var/vcap/jobs/" + job + "/bin/drain.ps1 " + change + " hash_unchanged"
	}
	return "/var/vcap/jobs/" + job + "/bin/drain " + change + " hash_unchanged"
}

func TestStopSystemdJobRunsShutdownDrainBeforeStoppingAndClearsDropIns(t *testing.T) {
	skipLinuxOnly(t)
	fs, runner, dirs, ctl := setup(t)
	if err := fs.WriteFileString("/var/vcap/jobs/api/bin/drain", ""); err != nil {
		t.Fatal(err)
	}
	runner.AddProcess(drainCommand("api", "job_shutdown"), &fakesys.FakeProcess{WaitResult: boshsys.Result{Stdout: "0"}})
	if err := ctl.Run([]string{"stop", "api"}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(runner.commands, "\n"); got != "systemctl daemon-reload\ndrain "+drainCommand("api", "job_shutdown")+"\nsystemctl stop "+apiChk+" "+apiUnit+"\nsystemctl daemon-reload" {
		t.Fatalf("stop command order = %q", got)
	}
	for _, unit := range []string{apiChk, apiUnit} {
		if fs.FileExists("/run/systemd/system/" + unit + ".d/agent-drain.conf") {
			t.Fatalf("drain drop-in remains for %s", unit)
		}
	}
	if len(localStops(t, fs, dirs)) != 1 {
		t.Fatal("successful drained stop did not record a local stop")
	}
}

func TestShutdownDrainUsesStatusPollingForNegativeOutput(t *testing.T) {
	skipLinuxOnly(t)
	fs, runner, _, ctl := setup(t)
	if err := fs.WriteFileString("/var/vcap/jobs/api/bin/drain", ""); err != nil {
		t.Fatal(err)
	}
	runner.AddProcess(drainCommand("api", "job_shutdown"), &fakesys.FakeProcess{WaitResult: boshsys.Result{Stdout: "-1"}})
	runner.AddProcess(drainCommand("api", "job_check_status"), &fakesys.FakeProcess{WaitResult: boshsys.Result{Stdout: "0"}})
	if err := ctl.Run([]string{"stop", "api"}); err != nil {
		t.Fatal(err)
	}
	if !runner.ran("drain "+drainCommand("api", "job_shutdown")) || !runner.ran("drain "+drainCommand("api", "job_check_status")) {
		t.Fatalf("dynamic drain did not poll status: %#v", runner.commands)
	}
	if len(runner.RunComplexCommands) != 2 || runner.RunComplexCommands[0].Env["BOSH_JOB_STATE"] == "" {
		t.Fatalf("drain did not use agent shutdown environment: %#v", runner.RunComplexCommands)
	}
}

func TestStopMonitJobUnmonitorsBeforeShutdownDrain(t *testing.T) {
	skipLinuxOnly(t)
	fs, runner, _, ctl := setup(t)
	if err := fs.WriteFileString("/var/vcap/jobs/db/bin/drain", ""); err != nil {
		t.Fatal(err)
	}
	runner.AddProcess(drainCommand("db", "job_shutdown"), &fakesys.FakeProcess{WaitResult: boshsys.Result{Stdout: "0"}})
	runner.on(monit+" summary", "Process 'pg-backup' not monitored\nFile 'pg-conf' not monitored\nProcess 'postgres' not monitored\n")
	if err := ctl.Run([]string{"stop", "db"}); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(runner.commands, "\n")
	if !strings.HasPrefix(got, monit+" unmonitor pg-backup\n"+monit+" unmonitor pg-conf\n"+monit+" unmonitor postgres\ndrain "+drainCommand("db", "job_shutdown")) {
		t.Fatalf("Monit drain order = %q", got)
	}
}

func TestFailedShutdownDrainLeavesJobRunningAndClearsDrainState(t *testing.T) {
	skipLinuxOnly(t)
	fs, runner, dirs, ctl := setup(t)
	if err := fs.WriteFileString("/var/vcap/jobs/api/bin/drain", ""); err != nil {
		t.Fatal(err)
	}
	runner.AddProcess(drainCommand("api", "job_shutdown"), &fakesys.FakeProcess{WaitResult: boshsys.Result{Stdout: "0", Stderr: "drain failed", ExitStatus: 1, Error: errors.New("exit status 1")}})
	err := ctl.Run([]string{"stop", "api"})
	if err == nil || !strings.Contains(err.Error(), "drain failed") {
		t.Fatalf("want drain output in error, got %v", err)
	}
	if runner.ran("systemctl stop " + apiChk + " " + apiUnit) {
		t.Fatalf("failed drain stopped the job: %#v", runner.commands)
	}
	if len(localStops(t, fs, dirs)) != 0 {
		t.Fatal("failed drain recorded a local stop")
	}
	for _, unit := range []string{apiChk, apiUnit} {
		if fs.FileExists("/run/systemd/system/" + unit + ".d/agent-drain.conf") {
			t.Fatalf("failed drain left restart disabled for %s", unit)
		}
	}
}

func TestFailedShutdownDrainDoesNotRestorePreviouslyStoppedMonitProcess(t *testing.T) {
	skipLinuxOnly(t)
	fs, runner, dirs, ctl := setup(t)
	if err := fs.WriteFileString("/var/vcap/jobs/db/bin/drain", ""); err != nil {
		t.Fatal(err)
	}
	runner.on(monit+" summary", "Process 'postgres' not monitored\n")
	if err := ctl.Run([]string{"stop", "--process", "postgres", "db"}); err != nil {
		t.Fatal(err)
	}
	runner.AddProcess(drainCommand("db", "job_shutdown"), &fakesys.FakeProcess{WaitResult: boshsys.Result{Stdout: "0", Stderr: "drain failed", ExitStatus: 1, Error: errors.New("exit status 1")}})
	err := ctl.Run([]string{"stop", "db"})
	if err == nil || !strings.Contains(err.Error(), "drain failed") {
		t.Fatalf("want drain output in error, got %v", err)
	}
	if runner.ran(monit + " monitor postgres") {
		t.Fatalf("failed whole-job drain restored the previously stopped process: %#v", runner.commands)
	}
	if !runner.ran(monit+" monitor pg-backup") || !runner.ran(monit+" monitor pg-conf") {
		t.Fatalf("failed drain did not restore the other services: %#v", runner.commands)
	}
	stops := localStops(t, fs, dirs)
	if len(stops) != 1 || strings.Join(stops[0].Processes, ",") != "postgres" {
		t.Fatalf("local stop record = %#v", stops)
	}
}

func TestSkipDrainAndProcessStopDoNotRunDrain(t *testing.T) {
	skipLinuxOnly(t)
	for _, args := range [][]string{{"stop", "--skip-drain", "api"}, {"stop", "-p", "web", "api"}} {
		fs, runner, _, ctl := setup(t)
		if err := fs.WriteFileString("/var/vcap/jobs/api/bin/drain", ""); err != nil {
			t.Fatal(err)
		}
		if err := ctl.Run(args); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		for _, command := range runner.commands {
			if strings.HasPrefix(command, "drain ") || command == "systemctl daemon-reload" {
				t.Fatalf("%v unexpectedly ran drain/unmonitor: %#v", args, runner.commands)
			}
		}
	}
}

func TestStartProcessClearsItsDrainDropIn(t *testing.T) {
	skipLinuxOnly(t)
	fs, runner, _, ctl := setup(t)
	dropIn := "/run/systemd/system/" + apiUnit + ".d/agent-drain.conf"
	if err := fs.WriteFileString(dropIn, "[Service]\nRestart=no\n"); err != nil {
		t.Fatal(err)
	}
	runner.on(showArgs+apiUnit, "Id="+apiUnit+"\nActiveState=active\nSubState=running\nJob=\nNRestarts=0\n")
	if err := ctl.Run([]string{"start", "-p", "web", "api"}); err != nil {
		t.Fatal(err)
	}
	if fs.FileExists(dropIn) || !runner.ran("systemctl daemon-reload") {
		t.Fatalf("start did not clear and reload the drain drop-in: %#v", runner.commands)
	}
}

func TestStartSystemdJobFailsWhenAUnitFailsItsFirstTry(t *testing.T) {
	skipLinuxOnly(t)
	_, runner, _, ctl := setup(t)
	runner.on(showArgs+apiChk+" "+apiUnit,
		"Id="+apiChk+"\nActiveState=active\nSubState=running\nJob=\nNRestarts=0\n\nId="+apiUnit+"\nActiveState=activating\nSubState=auto-restart\nJob=\nNRestarts=0\n")
	err := ctl.Run([]string{"start", "api"})
	if err == nil || !strings.Contains(err.Error(), apiUnit) {
		t.Fatalf("want first-try failure naming %s, got %v", apiUnit, err)
	}
}

func TestStartFailsWhenTheDirectorStoppedTheInstance(t *testing.T) {
	skipLinuxOnly(t)
	for _, marker := range []string{"/var/vcap/data/bosh-agent/systemd-stopped", "/var/vcap/monit/stopped"} {
		fs, runner, dirs, ctl := setup(t)
		if err := fs.WriteFileString(marker, ""); err != nil {
			t.Fatal(err)
		}
		if err := jobsupervisor.WriteLocalStop(fs, dirs, jobsupervisor.LocalStop{Job: "api"}); err != nil {
			t.Fatal(err)
		}
		for _, job := range []string{"api", "db"} {
			err := ctl.Run([]string{"start", job})
			if err == nil || !strings.Contains(err.Error(), "stopped by the Director") {
				t.Fatalf("%s: want Director-stop error, got %v", marker, err)
			}
		}
		if len(runner.commands) != 0 || len(localStops(t, fs, dirs)) != 1 {
			t.Fatalf("refused start still acted: %#v", runner.commands)
		}
	}
}

func TestForceStartOverridesADirectorStop(t *testing.T) {
	skipLinuxOnly(t)
	fs, runner, _, ctl := setup(t)
	if err := fs.WriteFileString("/var/vcap/data/bosh-agent/systemd-stopped", ""); err != nil {
		t.Fatal(err)
	}
	units := apiChk + " " + apiUnit
	runner.on(showArgs+units,
		"Id="+apiChk+"\nActiveState=active\nSubState=running\nJob=\nNRestarts=0\n\nId="+apiUnit+"\nActiveState=active\nSubState=running\nJob=\nNRestarts=0\n")
	if err := ctl.Run([]string{"start", "--force", "api"}); err != nil {
		t.Fatal(err)
	}
	if !runner.ran("systemctl start --no-block " + units) {
		t.Fatalf("forced start ran %#v", runner.commands)
	}
	if !fs.FileExists("/var/vcap/data/bosh-agent/systemd-stopped") {
		t.Fatal("a forced start must leave the Director stop intent in place")
	}
}

func TestStopOnADirectorStoppedInstanceStillStops(t *testing.T) {
	skipLinuxOnly(t)
	fs, runner, _, ctl := setup(t)
	if err := fs.WriteFileString("/var/vcap/data/bosh-agent/systemd-stopped", ""); err != nil {
		t.Fatal(err)
	}
	if err := ctl.Run([]string{"stop", "api"}); err != nil {
		t.Fatal(err)
	}
	if !runner.ran("systemctl stop " + apiChk + " " + apiUnit) {
		t.Fatalf("stop after a forced start must stop the job: %#v", runner.commands)
	}
}

func TestStopMonitJobStopsItsServicesAndWaitsForMonitSummary(t *testing.T) {
	skipLinuxOnly(t)
	fs, runner, dirs, ctl := setup(t)
	runner.on(monit+" summary",
		"The Monit daemon 5.2.5 uptime: 3m\n\nProcess 'postgres'                  running\nProcess 'pg-backup'                 not monitored - stop pending\nFile 'pg-conf'                      accessible\nProcess 'other'                     running\n",
		"Process 'postgres'                  not monitored\nProcess 'pg-backup'                 not monitored\nFile 'pg-conf'                      not monitored\nProcess 'other'                     running\n",
	)
	if err := ctl.Run([]string{"stop", "db"}); err != nil {
		t.Fatal(err)
	}
	for _, service := range []string{"postgres", "pg-backup", "pg-conf"} {
		if !runner.ran(monit + " stop " + service) {
			t.Fatalf("did not stop %s: %#v", service, runner.commands)
		}
	}
	if runner.ran(monit + " stop other") {
		t.Fatal("stopped a service of another job")
	}
	stops := localStops(t, fs, dirs)
	if len(stops) != 1 || strings.Join(stops[0].Processes, ",") != "pg-backup,pg-conf,postgres" {
		t.Fatalf("local stop record = %#v", stops)
	}
	if strings.Count(strings.Join(runner.commands, "\n"), "summary") != 2 {
		t.Fatalf("did not wait for monit summary: %#v", runner.commands)
	}
}

func TestStartMonitJobWaitsUntilRunningAndReportsFailures(t *testing.T) {
	skipLinuxOnly(t)
	fs, runner, dirs, ctl := setup(t)
	if err := jobsupervisor.WriteLocalStop(fs, dirs, jobsupervisor.LocalStop{Job: "db"}); err != nil {
		t.Fatal(err)
	}
	runner.on(monit+" summary",
		"Process 'postgres' not monitored - start pending\nProcess 'pg-backup' initializing\nFile 'pg-conf' not monitored\n",
		"Process 'postgres' running\nProcess 'pg-backup' running\nFile 'pg-conf' accessible\n",
	)
	if err := ctl.Run([]string{"start", "db"}); err != nil {
		t.Fatal(err)
	}
	if !runner.ran(monit+" start postgres") || len(localStops(t, fs, dirs)) != 0 {
		t.Fatalf("start did not start services or clear the record: %#v", runner.commands)
	}

	runner.on(monit+" summary", "Process 'postgres' Execution failed\nProcess 'pg-backup' running\nFile 'pg-conf' accessible\n")
	if err := ctl.Run([]string{"start", "db"}); err == nil || !strings.Contains(err.Error(), "postgres") {
		t.Fatalf("want failure naming postgres, got %v", err)
	}
}

func TestMonitWaitTimesOut(t *testing.T) {
	skipLinuxOnly(t)
	_, runner, _, ctl := setup(t)
	const summary = "Process 'postgres' running\nProcess 'pg-backup' running\nFile 'pg-conf' accessible\n"
	runner.on(monit+" summary", summary)
	if err := ctl.Run([]string{"stop", "db"}); err == nil || !strings.Contains(err.Error(), "Timed out") {
		t.Fatalf("want timeout, got %v", err)
	}
	if !runner.ran(monit + " summary") {
		t.Fatal("Monit summary response was not consumed")
	}
}

func TestMonitProcessSelectionAcceptsSingleQuotedCheckNames(t *testing.T) {
	skipLinuxOnly(t)
	fs, runner, _, ctl := setup(t)
	if err := fs.WriteFileString("/var/vcap/jobs/db/monit", "check process 'postgres'\n"); err != nil {
		t.Fatal(err)
	}
	runner.on(monit+" summary", "Process 'postgres' not monitored\n")
	if err := ctl.Run([]string{"stop", "--process", "postgres", "db"}); err != nil {
		t.Fatal(err)
	}
	if !runner.ran(monit + " stop postgres") {
		t.Fatalf("single-quoted service was not selected: %#v", runner.commands)
	}
}

func TestRejectsUnknownJobsUnsupervisedJobsAndBadUsage(t *testing.T) {
	_, runner, _, ctl := setup(t)
	for _, args := range [][]string{{}, {"stop"}, {"restart", "api"}, {"stop", "api", "extra"}, {"stop", "missing"}, {"stop", "errand"}, {"stop", "--force", "api"}, {"start", "--force"}, {"start", "--bogus", "api"}} {
		if err := ctl.Run(args); err == nil {
			t.Fatalf("%v: expected an error", args)
		}
	}
	if len(runner.commands) != 0 {
		t.Fatalf("rejected commands still acted: %#v", runner.commands)
	}
}

func TestSystemdStopFailureIsReported(t *testing.T) {
	skipLinuxOnly(t)
	_, runner, _, ctl := setup(t)
	runner.errs["systemctl stop "+apiChk+" "+apiUnit] = errors.New("boom")
	if err := ctl.Run([]string{"stop", "api"}); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("want stop failure, got %v", err)
	}
}
