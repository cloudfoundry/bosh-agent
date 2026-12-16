//go:build !windows

package jobsupervisor

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	bosherr "github.com/cloudfoundry/bosh-utils/errors"
	boshlog "github.com/cloudfoundry/bosh-utils/logger"
	boshsys "github.com/cloudfoundry/bosh-utils/system"
	"gopkg.in/yaml.v3"

	"github.com/cloudfoundry/bosh-agent/v2/agent/applier/models"
	boshdir "github.com/cloudfoundry/bosh-agent/v2/settings/directories"
)

const (
	systemdUnitDirectory = "/run/systemd/system"
	systemdJobsTarget    = "bosh-jobs.target"
)

type bpmJobRegistration struct {
	config      bpmConfig
	startsAfter []string
}

type systemdJobSupervisor struct {
	fs           boshsys.FileSystem
	runner       systemctl
	logger       boshlog.Logger
	dirProvider  boshdir.Provider
	mu           sync.Mutex
	jobs         map[string]bpmJobRegistration
	restarts     map[string]string
	configured   bool
	firstTryPoll time.Duration
}

func NewSystemdJobSupervisor(fs boshsys.FileSystem, runner systemctl, logger boshlog.Logger, dirProvider boshdir.Provider) JobSupervisor {
	return &systemdJobSupervisor{fs: fs, runner: runner, logger: logger, dirProvider: dirProvider, jobs: make(map[string]bpmJobRegistration), restarts: make(map[string]string), firstTryPoll: 500 * time.Millisecond}
}

func (s *systemdJobSupervisor) ConfigureBPMJob(jobName string, _ int, configPath string, startsAfter []string) error {
	contents, err := s.fs.ReadFile(configPath)
	if err != nil {
		return bosherr.WrapErrorf(err, "Reading config/bpm.yml for job %s", jobName)
	}
	var config bpmConfig
	if err := yaml.Unmarshal(contents, &config); err != nil {
		return bosherr.WrapErrorf(err, "Parsing config/bpm.yml for job %s", jobName)
	}
	if err := validateBPMConfig(config); err != nil {
		return bosherr.WrapErrorf(err, "Validating config/bpm.yml for job %s", jobName)
	}
	s.mu.Lock()
	s.jobs[jobName] = bpmJobRegistration{config: config, startsAfter: append([]string(nil), startsAfter...)}
	s.configured = true
	s.mu.Unlock()
	return nil
}

// RecoverBPMJobs restores the installed units after bootstrap. With
// deferStart (a reboot that runs the Q6 sequence) it only regenerates units:
// the reboot sequence starts them after pre-start.
func (s *systemdJobSupervisor) RecoverBPMJobs(jobs []models.Job, deferStart bool) error {
	var selected []models.Job
	for _, job := range jobs {
		supervisor, err := ResolveJobSupervisor(job.SchemaVersion, job.Supervisor)
		if err != nil {
			return err
		}
		if supervisor != "bpm" {
			continue
		}
		selected = append(selected, job)
		configPath := filepath.Join(s.dirProvider.JobsDir(), job.Name, "config", "bpm.yml")
		if err := s.ConfigureBPMJob(job.Name, 0, configPath, job.StartsAfter); err != nil {
			return err
		}
	}
	if len(selected) == 0 {
		return nil
	}
	units := s.units()
	allPresent := len(units) > 0
	for _, unit := range units {
		if !s.fs.FileExists(filepath.Join(systemdUnitDirectory, unit)) {
			allPresent = false
			break
		}
	}
	if allPresent && s.inventoryMatches(units) {
		if s.loadedInventoryMatches() {
			return nil
		}
	}
	if err := s.Reload(); err != nil {
		return err
	}
	if !deferStart && !s.fs.FileExists(s.stopIntentPath()) {
		return s.startRecovered()
	}
	return nil
}

// startRecovered starts every unit except those of locally stopped jobs
// (bosh-job-ctl stop), which only a Director start or bosh-job-ctl start may
// start again.
func (s *systemdJobSupervisor) startRecovered() error {
	stops, err := ReadLocalStops(s.fs, s.dirProvider)
	if err != nil {
		return err
	}
	stopped := make(map[string]bool)
	for _, stop := range stops {
		for _, process := range stop.Processes {
			stopped[process] = true
		}
	}
	if len(stopped) == 0 {
		return s.Start()
	}
	var units []string
	for _, unit := range s.units() {
		if !stopped[s.identity(unit)] {
			units = append(units, unit)
		}
	}
	if len(units) == 0 {
		return nil
	}
	return s.start(units)
}

func (s *systemdJobSupervisor) inventoryMatches(units []string) bool {
	contents, err := s.fs.ReadFile(s.inventoryPath())
	if err != nil {
		return false
	}
	var inventory map[string]SystemdUnitIdentity
	if err := json.Unmarshal(contents, &inventory); err != nil || len(inventory) != len(units) {
		return false
	}
	for _, unit := range units {
		identity, found := inventory[unit]
		if !found || identity.Job+"/"+identity.Process != s.identity(unit) {
			return false
		}
	}
	return true
}

func (s *systemdJobSupervisor) loadedInventoryMatches() bool {
	current, err := s.fs.ReadFile(s.inventoryPath())
	if err != nil {
		return false
	}
	loaded, err := s.fs.ReadFile(s.loadedInventoryPath())
	return err == nil && string(current) == string(loaded)
}

func (s *systemdJobSupervisor) BeginJobConfiguration() {
	s.mu.Lock()
	s.jobs = make(map[string]bpmJobRegistration)
	s.configured = true
	s.mu.Unlock()
}

func (s *systemdJobSupervisor) AddJob(jobName string, index int, configPath string) error {
	return s.ConfigureBPMJob(jobName, index, configPath, nil)
}

func (s *systemdJobSupervisor) Reload() error {
	s.mu.Lock()
	jobs := make(map[string]bpmJobRegistration, len(s.jobs))
	for name, registration := range s.jobs {
		jobs[name] = registration
	}
	s.mu.Unlock()

	unitContents := make(map[string]string)
	identities := make(map[string]SystemdUnitIdentity)
	processNames := make(map[string]map[string]bpmProcess)
	for jobName, registration := range jobs {
		processNames[jobName] = make(map[string]bpmProcess, len(registration.config.Processes))
		for _, process := range registration.config.Processes {
			processNames[jobName][process.Name] = process
		}
	}
	for jobName, registration := range jobs {
		for _, process := range registration.config.Processes {
			var afterUnits []string
			for _, dependency := range registration.startsAfter {
				dependencyNames := make([]string, 0, len(processNames[dependency]))
				for name := range processNames[dependency] {
					dependencyNames = append(dependencyNames, name)
				}
				sort.Strings(dependencyNames)
				for _, dependencyName := range dependencyNames {
					afterUnits = append(afterUnits, systemdUnitName(dependency, dependencyName))
				}
			}
			content, err := generateSystemdUnit(jobName, process, s.bpmPath(), afterUnits, processNames[jobName])
			if err != nil {
				return bosherr.WrapErrorf(err, "Generating systemd unit for %s/%s", jobName, process.Name)
			}
			unitContents[systemdUnitName(jobName, process.Name)] = content
			identities[systemdUnitName(jobName, process.Name)] = SystemdUnitIdentity{Job: jobName, Process: process.Name}
		}
	}
	if err := validateStartsAfter(jobs); err != nil {
		return err
	}
	target := "[Unit]\nDescription=BOSH jobs\nAllowIsolate=no\n"
	unitNames := make([]string, 0, len(unitContents))
	for name := range unitContents {
		unitNames = append(unitNames, name)
	}
	sort.Strings(unitNames)
	for _, name := range unitNames {
		target += "Wants=" + name + "\n"
	}
	if err := s.fs.MkdirAll(systemdUnitDirectory, 0755); err != nil {
		return bosherr.WrapError(err, "Creating systemd unit directory")
	}
	for _, name := range unitNames {
		if err := s.writeAtomic(filepath.Join(systemdUnitDirectory, name), unitContents[name]); err != nil {
			return bosherr.WrapErrorf(err, "Writing systemd unit %s", name)
		}
	}
	if err := s.writeAtomic(filepath.Join(systemdUnitDirectory, systemdJobsTarget), target); err != nil {
		return bosherr.WrapError(err, "Writing systemd grouping target")
	}
	if err := s.removeStaleUnits(identities); err != nil {
		return err
	}
	manifest, err := json.Marshal(identities)
	if err != nil {
		return bosherr.WrapError(err, "Serializing systemd unit inventory")
	}
	if err := s.writeAtomic(s.inventoryPath(), string(manifest)); err != nil {
		return bosherr.WrapError(err, "Persisting systemd unit inventory")
	}
	if _, _, _, err := s.runner.RunCommand("systemctl", "daemon-reload"); err != nil {
		return bosherr.WrapError(err, "Running systemctl daemon-reload")
	}
	if err := s.writeAtomic(s.loadedInventoryPath(), string(manifest)); err != nil {
		return bosherr.WrapError(err, "Recording daemon-reloaded systemd inventory")
	}
	return nil
}

func (s *systemdJobSupervisor) Start() error {
	s.mu.Lock()
	hasJobs := len(s.jobs) > 0
	s.mu.Unlock()
	if !hasJobs {
		return nil
	}
	return s.start([]string{systemdJobsTarget})
}

func (s *systemdJobSupervisor) start(startNames []string) error {
	for _, unit := range s.units() {
		if err := s.fs.RemoveAll(filepath.Join(systemdUnitDirectory, unit+".d", "agent-drain.conf")); err != nil {
			return bosherr.WrapErrorf(err, "Clearing drain drop-in for %s", unit)
		}
	}
	if _, _, _, err := s.runner.RunCommand("systemctl", "daemon-reload"); err != nil {
		return bosherr.WrapError(err, "Reloading systemd before start")
	}
	resetArgs := append([]string{"reset-failed"}, s.units()...)
	resetArgs = append(resetArgs, systemdJobsTarget)
	if _, _, _, err := s.runner.RunCommand("systemctl", resetArgs...); err != nil {
		s.logger.Debug("systemdJobSupervisor", "Reset-failed before start: %s", err)
	}
	if err := s.fs.RemoveAll(s.stopIntentPath()); err != nil {
		return bosherr.WrapError(err, "Clearing systemd stop intent")
	}
	startArgs := append([]string{"start", "--no-block"}, startNames...)
	if _, _, _, err := s.runner.RunCommand("systemctl", startArgs...); err != nil {
		return bosherr.WrapError(err, "Starting systemd jobs")
	}
	s.mu.Lock()
	s.restarts = make(map[string]string)
	s.mu.Unlock()
	return nil
}

// StartBPMJobs starts every unit through the grouping target without waiting.
func (s *systemdJobSupervisor) StartBPMJobs() error {
	return s.Start()
}

// WaitBPMJobsFirstTry waits until every unit is active on its first attempt
// or has failed it (Q6).
func (s *systemdJobSupervisor) WaitBPMJobsFirstTry(ctx context.Context) error {
	units := s.units()
	if len(units) == 0 {
		return nil
	}
	return WaitSystemdFirstTry(ctx, s.runner, units, s.firstTryPoll)
}

func (s *systemdJobSupervisor) Stop() error {
	if err := s.fs.MkdirAll(filepath.Dir(s.stopIntentPath()), 0755); err != nil {
		return bosherr.WrapError(err, "Creating systemd state directory")
	}
	if err := s.fs.WriteFileString(s.stopIntentPath(), "stopped"); err != nil {
		return bosherr.WrapError(err, "Persisting systemd stop intent")
	}
	if _, _, _, err := s.runner.RunCommand("systemctl", "stop", systemdJobsTarget); err != nil {
		return bosherr.WrapError(err, "Stopping systemd jobs target")
	}
	return nil
}

func (s *systemdJobSupervisor) StopAndWait() error {
	if err := s.Stop(); err != nil {
		return err
	}
	deadline := time.Now().Add(5 * time.Minute)
	for time.Now().Before(deadline) {
		states, err := s.unitStates()
		if err != nil {
			return err
		}
		stopped := true
		for _, state := range states {
			if state.active != "inactive" && state.active != "failed" {
				stopped = false
			}
		}
		if stopped {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return bosherr.Error("Timed out waiting for systemd jobs to stop")
}

func (s *systemdJobSupervisor) Unmonitor() error {
	for _, unit := range s.units() {
		dropIn := filepath.Join(systemdUnitDirectory, unit+".d", "agent-drain.conf")
		if err := s.fs.MkdirAll(filepath.Dir(dropIn), 0755); err != nil {
			return bosherr.WrapErrorf(err, "Creating drain drop-in for %s", unit)
		}
		if err := s.fs.WriteFileString(dropIn, "[Service]\nRestart=no\n"); err != nil {
			return bosherr.WrapErrorf(err, "Writing drain drop-in for %s", unit)
		}
	}
	if len(s.units()) > 0 {
		if _, _, _, err := s.runner.RunCommand("systemctl", "daemon-reload"); err != nil {
			return bosherr.WrapError(err, "Reloading systemd after unmonitor")
		}
	}
	return nil
}

func (s *systemdJobSupervisor) Status() string {
	if len(s.units()) == 0 {
		if !s.isConfigured() {
			return "unknown"
		}
		return "running"
	}
	states, err := s.unitStates()
	if err != nil {
		return "failing"
	}
	// Aggregate over every unit, as the composite supervisor does: failing
	// beats starting beats stopped beats running, so no unit hides another.
	// A unit that is neither starting, active nor inactive (a crash retry,
	// deactivating) is failing too.
	starting, anyInactive, allInactive := false, false, true
	for _, state := range states {
		switch {
		case state.restarted:
			return "failing"
		case state.isStarting():
			starting = true
			allInactive = false
		case state.active == "inactive":
			anyInactive = true
		case state.active == "active":
			allInactive = false
		default:
			return "failing"
		}
	}
	if starting {
		return "starting"
	}
	if allInactive && s.fs.FileExists(s.stopIntentPath()) {
		return "stopped"
	}
	if anyInactive {
		return "failing"
	}
	return "running"
}

func (s *systemdJobSupervisor) Processes() ([]Process, error) {
	states, err := s.unitStates()
	if err != nil {
		return nil, err
	}
	var result []Process
	for _, unit := range s.units() {
		state, found := states[unit]
		if !found {
			return nil, bosherr.Errorf("systemd did not return state for unit %s", unit)
		}
		processState := "failing"
		if state.restarted {
			processState = "failing"
		} else if state.active == "active" {
			processState = "running"
		} else if state.isStarting() {
			processState = "starting"
		} else if state.active == "inactive" && s.fs.FileExists(s.stopIntentPath()) {
			processState = "stopped"
		}
		result = append(result, Process{Name: s.identity(unit), State: processState})
	}
	return result, nil
}

func (s *systemdJobSupervisor) MonitorJobFailures(_ JobFailureHandler) error { return nil }
func (s *systemdJobSupervisor) HealthRecorder(string)                        {}

func (s *systemdJobSupervisor) RemoveAllJobs() error {
	unitSet := make(map[string]struct{})
	if s.fs.FileExists(s.inventoryPath()) {
		contents, err := s.fs.ReadFile(s.inventoryPath())
		if err != nil {
			return bosherr.WrapError(err, "Reading systemd inventory")
		}
		var inventory map[string]SystemdUnitIdentity
		if err := json.Unmarshal(contents, &inventory); err != nil {
			return bosherr.WrapError(err, "Parsing systemd inventory")
		}
		for unit := range inventory {
			unitSet[unit] = struct{}{}
		}
	}
	files, err := s.fs.Glob(filepath.Join(systemdUnitDirectory, "bosh-job-*.service"))
	if err != nil {
		return bosherr.WrapError(err, "Finding generated systemd units before removal")
	}
	for _, file := range files {
		unitSet[filepath.Base(file)] = struct{}{}
	}
	units := make([]string, 0, len(unitSet))
	for unit := range unitSet {
		units = append(units, unit)
	}
	sort.Strings(units)
	if len(units) > 0 {
		args := append([]string{"stop"}, units...)
		if _, _, _, err := s.runner.RunCommand("systemctl", args...); err != nil {
			return bosherr.WrapError(err, "Stopping systemd jobs before removal")
		}
	}
	for _, unit := range units {
		if err := s.fs.RemoveAll(filepath.Join(systemdUnitDirectory, unit)); err != nil {
			return bosherr.WrapErrorf(err, "Removing systemd unit %s", unit)
		}
		if err := s.fs.RemoveAll(filepath.Join(systemdUnitDirectory, unit+".d")); err != nil {
			return bosherr.WrapErrorf(err, "Removing systemd drop-ins for %s", unit)
		}
	}
	s.mu.Lock()
	s.jobs = make(map[string]bpmJobRegistration)
	s.configured = true
	s.mu.Unlock()
	if err := s.fs.RemoveAll(s.loadedInventoryPath()); err != nil {
		return err
	}
	return s.fs.RemoveAll(s.inventoryPath())
}

type systemdUnitState struct {
	active, sub, job, jobType, restarts string
	restarted                           bool
}

// isStarting is true for a unit's first start attempt (still activating, or
// queued behind After=). An activating unit that systemd has restarted
// (NRestarts > 0) is retrying after a crash or start timeout: that is failing.
func (state systemdUnitState) isStarting() bool {
	firstAttempt := state.restarts == "" || state.restarts == "0"
	return state.active == "activating" && !strings.HasPrefix(state.sub, "auto-restart") && firstAttempt ||
		state.active == "inactive" && state.job != "" && state.jobType == "start"
}

func (s *systemdJobSupervisor) unitStates() (map[string]systemdUnitState, error) {
	units := s.units()
	result := make(map[string]systemdUnitState, len(units))
	if len(units) == 0 {
		return result, nil
	}
	args := []string{"show", "-p", "Id", "-p", "ActiveState", "-p", "SubState", "-p", "Job", "-p", "NRestarts"}
	args = append(args, units...)
	stdout, _, _, err := s.runner.RunCommand("systemctl", args...)
	if err != nil {
		return nil, bosherr.WrapError(err, "Querying systemd unit states")
	}
	var current string
	for _, line := range strings.Split(stdout, "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch key {
		case "Id":
			current = value
			result[current] = systemdUnitState{active: "unknown"}
		case "ActiveState":
			state := result[current]
			state.active = value
			result[current] = state
		case "SubState":
			state := result[current]
			state.sub = value
			result[current] = state
		case "Job":
			state := result[current]
			state.job = value
			result[current] = state
		case "NRestarts":
			state := result[current]
			state.restarts = value
			result[current] = state
		}
	}
	for _, unit := range units {
		if _, found := result[unit]; !found {
			return nil, bosherr.Errorf("systemd did not return state for unit %s", unit)
		}
	}
	s.mu.Lock()
	for unit, state := range result {
		if state.restarts == "" {
			continue
		}
		if previous, found := s.restarts[unit]; found && previous != state.restarts {
			state.restarted = true
			result[unit] = state
		}
		s.restarts[unit] = state.restarts
	}
	s.mu.Unlock()
	if stdout, _, _, err := s.runner.RunCommand("systemctl", "list-jobs", "--no-legend", "--plain"); err == nil {
		for _, line := range strings.Split(stdout, "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 4 {
				id, kind := fields[0], fields[2]
				for unit, state := range result {
					if state.job == id {
						state.jobType = kind
						result[unit] = state
					}
				}
			}
		}
	}
	return result, nil
}

func (s *systemdJobSupervisor) units() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var units []string
	for jobName, registration := range s.jobs {
		for _, process := range registration.config.Processes {
			units = append(units, systemdUnitName(jobName, process.Name))
		}
	}
	sort.Strings(units)
	return units
}

func (s *systemdJobSupervisor) identity(unit string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for jobName, registration := range s.jobs {
		for _, process := range registration.config.Processes {
			if systemdUnitName(jobName, process.Name) == unit {
				return jobName + "/" + process.Name
			}
		}
	}
	return unit
}

func (s *systemdJobSupervisor) isConfigured() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.configured
}

func (s *systemdJobSupervisor) writeAtomic(path, contents string) error {
	if err := s.fs.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	temporary := path + ".tmp"
	if err := s.fs.WriteFileString(temporary, contents); err != nil {
		return err
	}
	if err := s.fs.Rename(temporary, path); err != nil {
		if cleanupErr := s.fs.RemoveAll(temporary); cleanupErr != nil {
			s.logger.Warn("systemdJobSupervisor", "Removing temporary unit file %s: %s", temporary, cleanupErr)
		}
		return err
	}
	return nil
}

func (s *systemdJobSupervisor) removeStaleUnits(current map[string]SystemdUnitIdentity) error {
	prior := make(map[string]struct{})
	if s.fs.FileExists(s.inventoryPath()) {
		data, err := s.fs.ReadFile(s.inventoryPath())
		if err != nil {
			return bosherr.WrapError(err, "Reading prior systemd inventory")
		}
		var inventory map[string]SystemdUnitIdentity
		if err := json.Unmarshal(data, &inventory); err != nil {
			return bosherr.WrapError(err, "Parsing prior systemd inventory")
		}
		for unit := range inventory {
			prior[unit] = struct{}{}
		}
	}
	files, err := s.fs.Glob(filepath.Join(systemdUnitDirectory, "bosh-job-*.service"))
	if err != nil {
		return bosherr.WrapError(err, "Finding agent-generated systemd units")
	}
	for _, file := range files {
		unit := filepath.Base(file)
		prior[unit] = struct{}{}
	}
	var stale []string
	for unit := range prior {
		if _, found := current[unit]; found {
			continue
		}
		stale = append(stale, unit)
	}
	sort.Strings(stale)
	if len(stale) > 0 {
		args := append([]string{"stop"}, stale...)
		if _, _, _, err := s.runner.RunCommand("systemctl", args...); err != nil {
			return bosherr.WrapError(err, "Stopping stale systemd units before removal")
		}
	}
	for _, unit := range stale {
		if err := s.fs.RemoveAll(filepath.Join(systemdUnitDirectory, unit)); err != nil {
			return bosherr.WrapErrorf(err, "Removing stale systemd unit %s", unit)
		}
		if err := s.fs.RemoveAll(filepath.Join(systemdUnitDirectory, unit+".d")); err != nil {
			return bosherr.WrapErrorf(err, "Removing stale drop-ins for %s", unit)
		}
	}
	return nil
}

func (s *systemdJobSupervisor) bpmPath() string {
	deployed := filepath.Join(s.dirProvider.JobsDir(), "bpm", "bin", "bpm")
	if s.fs.FileExists(deployed) {
		return deployed
	}
	return "/usr/bin/bpm"
}

func (s *systemdJobSupervisor) inventoryPath() string {
	return SystemdInventoryPath(s.dirProvider)
}

func (s *systemdJobSupervisor) loadedInventoryPath() string {
	return filepath.Join(s.dirProvider.DataDir(), "bosh-agent", "systemd-units-loaded.json")
}

func (s *systemdJobSupervisor) stopIntentPath() string {
	return SystemdStopIntentPath(s.dirProvider)
}

func validateStartsAfter(jobs map[string]bpmJobRegistration) error {
	states := make(map[string]uint8, len(jobs))
	var visit func(string) error
	visit = func(job string) error {
		if states[job] == 1 {
			return bosherr.Errorf("starts_after cycle includes job %s", job)
		}
		if states[job] == 2 {
			return nil
		}
		states[job] = 1
		for _, dependency := range jobs[job].startsAfter {
			if _, found := jobs[dependency]; found {
				if err := visit(dependency); err != nil {
					return err
				}
			}
		}
		states[job] = 2
		return nil
	}
	for job := range jobs {
		if err := visit(job); err != nil {
			return err
		}
	}
	return nil
}
