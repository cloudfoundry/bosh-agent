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

	bosherr "github.com/cloudfoundry/bosh-utils/errors"
	boshsys "github.com/cloudfoundry/bosh-utils/system"

	boshas "github.com/cloudfoundry/bosh-agent/v2/agent/applier/applyspec"
	"github.com/cloudfoundry/bosh-agent/v2/jobsupervisor"
	boshdir "github.com/cloudfoundry/bosh-agent/v2/settings/directories"
)

const Usage = "usage: bosh-job-ctl stop <job> | start [--force] <job>"

type CmdRunner interface {
	RunCommand(string, ...string) (string, string, int, error)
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
	job       string
	units     []string
	services  []string
	processes []string
}

func (c Controller) Run(args []string) error {
	force := len(args) == 3 && args[0] == "start" && args[1] == "--force"
	if force {
		args = []string{args[0], args[2]}
	}
	if len(args) != 2 || args[0] != "stop" && args[0] != "start" || strings.HasPrefix(args[1], "-") {
		return bosherr.Error(Usage)
	}
	command, job := args[0], args[1]
	// A Director stop wins over unattended callers such as BBR unlock scripts;
	// --force is the break-glass override for someone debugging on the VM.
	if command == "start" && !force && jobsupervisor.DirectorStopped(c.fs, c.dirProvider) {
		return bosherr.Errorf("Cannot start job %s: the instance was stopped by the Director; use 'bosh start', or 'bosh-job-ctl start --force %s'", job, job)
	}
	t, err := c.target(job)
	if err != nil {
		return err
	}
	if command == "stop" {
		return c.stop(t)
	}
	return c.start(t)
}

func (c Controller) stop(t target) error {
	if err := jobsupervisor.WriteLocalStop(c.fs, c.dirProvider, jobsupervisor.LocalStop{Job: t.job, Processes: t.processes}); err != nil {
		return err
	}
	if len(t.units) > 0 {
		if _, _, _, err := c.runner.RunCommand("systemctl", append([]string{"stop"}, t.units...)...); err != nil {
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

func (c Controller) start(t target) error {
	if err := jobsupervisor.RemoveLocalStop(c.fs, c.dirProvider, t.job); err != nil {
		return err
	}
	if len(t.units) > 0 {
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
	t := target{job: job}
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
			}
		}
	}
	if len(t.units) == 0 {
		if t.services, err = c.monitServices(job); err != nil {
			return target{}, err
		}
		t.processes = append([]string(nil), t.services...)
	}
	if len(t.units) == 0 && len(t.services) == 0 {
		return target{}, bosherr.Errorf("Job %s has no supervised processes", job)
	}
	sort.Strings(t.units)
	sort.Strings(t.services)
	sort.Strings(t.processes)
	return t, nil
}

var monitCheck = regexp.MustCompile(`^\s*check\s+\S+\s+"?([^"\s]+)"?`)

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
