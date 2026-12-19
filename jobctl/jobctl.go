// Package jobctl implements `bosh-job-ctl stop|start <job>`: job-level
// control for scripts (e.g. BBR lock/unlock) that works the same for Monit and
// systemd-supervised jobs. It acts on monit/systemd directly and records local
// stops in the agent's tmpfs, which the running agent reads when reporting.
package jobctl

import (
	"context"
	"encoding/json"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"code.cloudfoundry.org/clock"
	bosherr "github.com/cloudfoundry/bosh-utils/errors"
	boshlog "github.com/cloudfoundry/bosh-utils/logger"
	boshsys "github.com/cloudfoundry/bosh-utils/system"

	boshas "github.com/cloudfoundry/bosh-agent/v2/agent/applier/applyspec"
	boshscript "github.com/cloudfoundry/bosh-agent/v2/agent/script"
	boshdrain "github.com/cloudfoundry/bosh-agent/v2/agent/script/drain"
	"github.com/cloudfoundry/bosh-agent/v2/jobsupervisor"
	boshdir "github.com/cloudfoundry/bosh-agent/v2/settings/directories"
)

const Usage = "usage: bosh-job-ctl stop [--process|-p <name>] [--skip-drain] <job> | start [--force] [--process|-p <name>] <job>"

const Help = Usage + `

stop drains the whole job when its bin/drain script exists. --skip-drain stops without running drain.
stop --process stops one process and never runs the job-level drain script.`

type CmdRunner interface {
	RunCommand(string, ...string) (string, string, int, error)
}

type drainCmdRunner interface {
	RunComplexCommandAsync(boshsys.Command) (boshsys.Process, error)
}

type Controller struct {
	fs           boshsys.FileSystem
	runner       CmdRunner
	dirProvider  boshdir.Provider
	poll         time.Duration
	monitTimeout time.Duration
}

func New(fs boshsys.FileSystem, runner CmdRunner, dirProvider boshdir.Provider, poll, monitTimeout time.Duration) Controller {
	return Controller{fs: fs, runner: runner, dirProvider: dirProvider, poll: poll, monitTimeout: monitTimeout}
}

// target is one job's supervised processes: systemd units, or Monit services.
type target struct {
	job            string
	units          []string
	services       []string
	processes      []string
	processNames   []string
	unitsByName    map[string]string
	servicesByName map[string]string
	spec           boshas.V1ApplySpec
}

func (c Controller) Run(args []string) error {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		return nil
	}
	command, job, process, force, skipDrain, err := parseArgs(args)
	if err != nil {
		return bosherr.Error(Usage)
	}
	// A Director stop wins over unattended callers such as BBR unlock scripts;
	// --force is the break-glass override for someone debugging on the VM.
	if command == "start" && !force && jobsupervisor.DirectorStopped(c.fs, c.dirProvider) {
		return bosherr.Errorf("Cannot start job %s: the instance was stopped by the Director; use 'bosh start', or 'bosh-job-ctl start --force %s'", job, job)
	}
	t, err := c.target(job)
	if err != nil {
		return err
	}
	if process != "" {
		t, err = t.process(process)
		if err != nil {
			return err
		}
	}
	if command == "stop" {
		return c.stop(t, process != "", skipDrain)
	}
	return c.start(t, process != "")
}

func parseArgs(args []string) (command, job, process string, force, skipDrain bool, err error) {
	if len(args) == 0 || args[0] != "stop" && args[0] != "start" {
		return "", "", "", false, false, bosherr.Error(Usage)
	}
	command = args[0]
	processSet := false
	for i := 1; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--force" && command == "start":
			force = true
		case arg == "--skip-drain" && command == "stop":
			skipDrain = true
		case arg == "--process" || arg == "-p":
			i++
			if i == len(args) || processSet || args[i] == "" {
				return "", "", "", false, false, bosherr.Error(Usage)
			}
			process = args[i]
			processSet = true
		case strings.HasPrefix(arg, "--process=") || strings.HasPrefix(arg, "-p="):
			if processSet || strings.SplitN(arg, "=", 2)[1] == "" {
				return "", "", "", false, false, bosherr.Error(Usage)
			}
			process = strings.SplitN(arg, "=", 2)[1]
			processSet = true
		case strings.HasPrefix(arg, "-") || job != "":
			return "", "", "", false, false, bosherr.Error(Usage)
		default:
			job = arg
		}
	}
	if job == "" {
		return "", "", "", false, false, bosherr.Error(Usage)
	}
	return command, job, process, force, skipDrain, nil
}

func (c Controller) stop(t target, processSelected, skipDrain bool) error {
	if !processSelected && !skipDrain {
		drain, err := c.drainScript(t)
		if err != nil {
			return err
		}
		if drain != nil {
			if err := c.unmonitorForDrain(t); err != nil {
				if restoreErr := c.restoreAfterDrain(t); restoreErr != nil {
					return bosherr.WrapErrorf(restoreErr, "Unmonitoring job %s for drain failed: %s", t.job, err)
				}
				return err
			}
			if err := drain.Run(); err != nil {
				cleanupErr := c.restoreAfterDrain(t)
				if cleanupErr != nil {
					return bosherr.WrapErrorf(cleanupErr, "Drain failed for job %s: %s", t.job, err)
				}
				return bosherr.WrapErrorf(err, "Draining job %s", t.job)
			}
			if err := c.addLocalStopProcesses(t.job, t.processes); err != nil {
				if restoreErr := c.restoreAfterDrain(t); restoreErr != nil {
					return bosherr.WrapErrorf(restoreErr, "Recording local stop of job %s failed: %s", t.job, err)
				}
				return err
			}
			stopErr := c.stopTarget(t, false)
			cleanupErr := jobsupervisor.ClearSystemdDrainDropIns(c.fs, c.runner, t.units)
			if stopErr != nil {
				if cleanupErr != nil {
					return bosherr.WrapErrorf(stopErr, "Clearing drain overrides failed: %s", cleanupErr)
				}
				return stopErr
			}
			return cleanupErr
		}
	}
	if err := c.addLocalStopProcesses(t.job, t.processes); err != nil {
		return err
	}
	return c.stopTarget(t, processSelected)
}

func (c Controller) unmonitorForDrain(t target) error {
	if len(t.units) > 0 {
		return jobsupervisor.UnmonitorSystemdUnits(c.fs, c.runner, t.units)
	}
	for _, service := range t.services {
		if _, _, _, err := c.runner.RunCommand(c.monitPath(), "unmonitor", service); err != nil {
			return bosherr.WrapErrorf(err, "Unmonitoring service %s for drain", service)
		}
	}
	return nil
}

func (c Controller) restoreAfterDrain(t target) error {
	if len(t.units) > 0 {
		return jobsupervisor.ClearSystemdDrainDropIns(c.fs, c.runner, t.units)
	}
	stops, err := jobsupervisor.ReadLocalStops(c.fs, c.dirProvider)
	if err != nil {
		return err
	}
	stopped := make(map[string]bool)
	for _, stop := range stops {
		if stop.Job == t.job {
			for _, process := range stop.Processes {
				stopped[process] = true
			}
		}
	}
	for _, service := range t.services {
		if stopped[service] {
			continue
		}
		if _, _, _, err := c.runner.RunCommand(c.monitPath(), "monitor", service); err != nil {
			return bosherr.WrapErrorf(err, "Restoring monit service %s after drain", service)
		}
	}
	return nil
}

func (c Controller) stopTarget(t target, processSelected bool) error {
	if len(t.units) > 0 {
		args := []string{"stop"}
		if processSelected {
			args = append(args, "--job-mode=ignore-dependencies")
		}
		args = append(args, t.units...)
		if _, _, _, err := c.runner.RunCommand("systemctl", args...); err != nil {
			return bosherr.WrapErrorf(err, "Stopping job %s", t.job)
		}
		return nil
	}
	for _, service := range t.services {
		if _, _, _, err := c.runner.RunCommand(c.monitPath(), "stop", service); err != nil {
			return bosherr.WrapErrorf(err, "Stopping monit service %s", service)
		}
	}
	return c.waitForMonit(t, func(status string) (bool, error) {
		return status == "not monitored", nil
	})
}

func (c Controller) drainScript(t target) (boshscript.CancellableScript, error) {
	logger := boshlog.NewLogger(boshlog.LevelNone)
	path := filepath.Join(c.dirProvider.JobBinDir(t.job), "drain"+boshscript.ScriptExt)
	if !c.fs.FileExists(path) {
		return nil, nil
	}
	runner, ok := c.runner.(drainCmdRunner)
	if !ok {
		return nil, bosherr.Error("Command runner cannot execute drain scripts")
	}
	return boshdrain.NewConcreteScript(c.fs, runner, t.job, path, boshdrain.NewShutdownParams(t.spec, nil), clock.NewClock(), logger), nil
}

func (c Controller) addLocalStopProcesses(job string, processes []string) error {
	stops, err := jobsupervisor.ReadLocalStops(c.fs, c.dirProvider)
	if err != nil {
		return err
	}
	for _, stop := range stops {
		if stop.Job != job {
			continue
		}
		seen := make(map[string]bool, len(stop.Processes))
		for _, process := range stop.Processes {
			seen[process] = true
		}
		for _, process := range processes {
			if !seen[process] {
				stop.Processes = append(stop.Processes, process)
			}
		}
		sort.Strings(stop.Processes)
		return jobsupervisor.WriteLocalStop(c.fs, c.dirProvider, stop)
	}
	return jobsupervisor.WriteLocalStop(c.fs, c.dirProvider, jobsupervisor.LocalStop{Job: job, Processes: processes})
}

func (c Controller) start(t target, partial bool) error {
	if partial {
		if err := c.removeLocalStopProcess(t.job, t.processes[0]); err != nil {
			return err
		}
	} else if err := jobsupervisor.RemoveLocalStop(c.fs, c.dirProvider, t.job); err != nil {
		return err
	}
	if len(t.units) > 0 {
		if err := jobsupervisor.ClearSystemdDrainDropIns(c.fs, c.runner, t.units); err != nil {
			return err
		}
		if err := jobsupervisor.StartSystemdFirstTry(c.runner, t.units, t.units); err != nil {
			return bosherr.WrapErrorf(err, "Starting job %s", t.job)
		}
		if err := jobsupervisor.WaitSystemdFirstTry(context.Background(), c.runner, t.units, c.poll); err != nil {
			return bosherr.WrapErrorf(err, "Starting job %s", t.job)
		}
		return nil
	}
	for _, service := range t.services {
		if _, _, _, err := c.runner.RunCommand(c.monitPath(), "start", service); err != nil {
			return bosherr.WrapErrorf(err, "Starting monit service %s", service)
		}
	}
	return c.waitForMonit(t, func(status string) (bool, error) {
		switch {
		case status == "running" || status == "accessible":
			return true, nil
		case strings.HasPrefix(status, "not monitored") || status == "initializing" || strings.Contains(status, "pending"):
			return false, nil
		default:
			return false, bosherr.Errorf("%s", status)
		}
	})
}

func (t target) process(name string) (target, error) {
	if unit, found := t.unitsByName[name]; found {
		t.units = []string{unit}
		t.processes = []string{t.job + "/" + name}
		return t, nil
	}
	if service, found := t.servicesByName[name]; found {
		t.services = []string{service}
		t.processes = []string{service}
		return t, nil
	}
	return target{}, bosherr.Errorf("Process %s is not part of job %s; available processes: %s", name, t.job, strings.Join(t.processNames, ", "))
}

func (c Controller) removeLocalStopProcess(job, process string) error {
	stops, err := jobsupervisor.ReadLocalStops(c.fs, c.dirProvider)
	if err != nil {
		return err
	}
	for _, stop := range stops {
		if stop.Job != job {
			continue
		}
		remaining := stop.Processes[:0]
		for _, stopped := range stop.Processes {
			if stopped != process {
				remaining = append(remaining, stopped)
			}
		}
		if len(remaining) == 0 {
			return jobsupervisor.RemoveLocalStop(c.fs, c.dirProvider, job)
		}
		stop.Processes = remaining
		return jobsupervisor.WriteLocalStop(c.fs, c.dirProvider, stop)
	}
	return nil
}

var monitSummaryLine = regexp.MustCompile(`^\S+\s+'([^']+)'\s+(.*?)\s*$`)

// waitForMonit polls `monit summary` until done reports every service of the
// job as settled, or a service fails, or monitTimeout passes.
func (c Controller) waitForMonit(t target, done func(string) (bool, error)) error {
	deadline := time.Now().Add(c.monitTimeout)
	for {
		stdout, _, _, err := c.runner.RunCommand(c.monitPath(), "summary")
		if err != nil {
			return bosherr.WrapError(err, "Getting monit summary")
		}
		statuses := map[string]string{}
		for _, line := range strings.Split(stdout, "\n") {
			if match := monitSummaryLine.FindStringSubmatch(line); match != nil {
				statuses[match[1]] = match[2]
			}
		}
		var waiting []string
		for _, service := range t.services {
			settled, err := done(statuses[service])
			if err != nil {
				return bosherr.WrapErrorf(err, "Monit service %s of job %s", service, t.job)
			}
			if !settled {
				waiting = append(waiting, service)
			}
		}
		if len(waiting) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return bosherr.Errorf("Timed out waiting for monit services %s of job %s", strings.Join(waiting, ", "), t.job)
		}
		time.Sleep(c.poll)
	}
}

func (c Controller) target(job string) (target, error) {
	spec, err := boshas.NewConcreteV1Service(c.fs, filepath.Join(c.dirProvider.BoshDir(), "spec.json")).Get()
	if err != nil {
		return target{}, bosherr.WrapError(err, "Reading the current apply spec")
	}
	supervisor := ""
	for _, specJob := range spec.Jobs() {
		if specJob.Name == job {
			if supervisor, err = jobsupervisor.ResolveJobSupervisor(specJob.SchemaVersion, specJob.Supervisor); err != nil {
				return target{}, err
			}
		}
	}
	if supervisor == "" {
		return target{}, bosherr.Errorf("Job %s is not deployed on this instance", job)
	}
	if supervisor == "none" {
		return target{}, bosherr.Errorf("Job %s has no supervised processes (supervisor: none)", job)
	}
	t := target{job: job, spec: spec, unitsByName: map[string]string{}, servicesByName: map[string]string{}}
	// The inventory, not the spec, says whether systemd runs the job: on
	// platforms without systemd support a bpm job falls back to Monit.
	if c.fs.FileExists(jobsupervisor.SystemdInventoryPath(c.dirProvider)) {
		contents, err := c.fs.ReadFile(jobsupervisor.SystemdInventoryPath(c.dirProvider))
		if err != nil {
			return target{}, bosherr.WrapError(err, "Reading systemd unit inventory")
		}
		var inventory map[string]jobsupervisor.SystemdUnitIdentity
		if err := json.Unmarshal(contents, &inventory); err != nil {
			return target{}, bosherr.WrapError(err, "Parsing systemd unit inventory")
		}
		for unit, identity := range inventory {
			if identity.Job == job {
				t.units = append(t.units, unit)
				t.processes = append(t.processes, identity.Job+"/"+identity.Process)
				t.processNames = append(t.processNames, identity.Process)
				t.unitsByName[identity.Process] = unit
			}
		}
	}
	if len(t.units) == 0 {
		if t.services, err = c.monitServices(job); err != nil {
			return target{}, err
		}
		t.processes = append([]string(nil), t.services...)
		for _, service := range t.services {
			t.processNames = append(t.processNames, service)
			t.servicesByName[service] = service
		}
	}
	if len(t.units) == 0 && len(t.services) == 0 {
		return target{}, bosherr.Errorf("Job %s has no supervised processes", job)
	}
	sort.Strings(t.units)
	sort.Strings(t.services)
	sort.Strings(t.processes)
	sort.Strings(t.processNames)
	return t, nil
}

var monitCheck = regexp.MustCompile(`^\s*check\s+\S+\s+['"]?([^'"\s]+)['"]?`)

// monitServices lists the services the job's monit files declare, the same
// files the agent registers with Monit for the job.
func (c Controller) monitServices(job string) ([]string, error) {
	jobDir := filepath.Join(c.dirProvider.JobsDir(), job)
	files, err := c.fs.Glob(filepath.Join(jobDir, "*.monit"))
	if err != nil {
		return nil, bosherr.WrapErrorf(err, "Finding monit files of job %s", job)
	}
	if c.fs.FileExists(filepath.Join(jobDir, "monit")) {
		files = append([]string{filepath.Join(jobDir, "monit")}, files...)
	}
	var services []string
	for _, file := range files {
		contents, err := c.fs.ReadFileString(file)
		if err != nil {
			return nil, bosherr.WrapErrorf(err, "Reading %s", file)
		}
		for _, line := range strings.Split(contents, "\n") {
			if match := monitCheck.FindStringSubmatch(line); match != nil {
				services = append(services, match[1])
			}
		}
	}
	return services, nil
}

func (c Controller) monitPath() string {
	return filepath.Join(c.dirProvider.BoshBinDir(), "monit")
}
