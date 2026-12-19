//go:build !windows

package jobsupervisor

import (
	"context"
	"sync"

	"github.com/cloudfoundry/bosh-agent/v2/agent/applier/models"
	bosherr "github.com/cloudfoundry/bosh-utils/errors"
	boshlog "github.com/cloudfoundry/bosh-utils/logger"
)

type compositeJobSupervisor struct {
	monit             JobSupervisor
	systemd           JobSupervisor
	mu                sync.Mutex
	monitJobs         map[string]string
	systemdJobs       map[string]struct{}
	stagedMonitJobs   map[string]string
	stagedSystemdJobs map[string]struct{}
	staging           bool
	configured        bool
}

func NewCompositeJobSupervisor(monit, systemd JobSupervisor, _ boshlog.Logger) JobSupervisor {
	return &compositeJobSupervisor{monit: monit, systemd: systemd, monitJobs: map[string]string{}, systemdJobs: map[string]struct{}{}}
}

func (s *compositeJobSupervisor) BeginJobConfiguration() {
	s.mu.Lock()
	s.stagedMonitJobs = map[string]string{}
	s.stagedSystemdJobs = map[string]struct{}{}
	s.staging = true
	s.configured = true
	s.mu.Unlock()
	if resetter, ok := s.systemd.(interface{ BeginJobConfiguration() }); ok {
		resetter.BeginJobConfiguration()
	}
}

func (s *compositeJobSupervisor) Reload() error {
	if err := s.monit.Reload(); err != nil {
		return err
	}
	if err := s.systemd.Reload(); err != nil {
		return err
	}
	s.mu.Lock()
	if s.staging {
		s.monitJobs = s.stagedMonitJobs
		s.systemdJobs = s.stagedSystemdJobs
		s.stagedMonitJobs = nil
		s.stagedSystemdJobs = nil
		s.staging = false
	}
	s.mu.Unlock()
	return nil
}

func (s *compositeJobSupervisor) AddJob(name string, index int, path string) error {
	s.mu.Lock()
	jobs := s.monitJobs
	if s.staging {
		jobs = s.stagedMonitJobs
	}
	if previous, found := jobs[name]; found && previous == path {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()
	if err := s.monit.AddJob(name, index, path); err != nil {
		return err
	}
	s.mu.Lock()
	if s.staging {
		s.stagedMonitJobs[name] = path
	} else {
		s.monitJobs[name] = path
	}
	s.configured = true
	s.mu.Unlock()
	return nil
}

func (s *compositeJobSupervisor) ConfigureBPMJob(name string, index int, path string, startsAfter []string) error {
	configurer, ok := s.systemd.(interface {
		ConfigureBPMJob(string, int, string, []string) error
	})
	if !ok {
		return bosherr.Error("systemd job supervisor is unavailable")
	}
	if err := configurer.ConfigureBPMJob(name, index, path, startsAfter); err != nil {
		return err
	}
	s.mu.Lock()
	if s.staging {
		s.stagedSystemdJobs[name] = struct{}{}
	} else {
		s.systemdJobs[name] = struct{}{}
	}
	s.configured = true
	s.mu.Unlock()
	return nil
}

func (s *compositeJobSupervisor) RecoverBPMJobs(jobs []models.Job, deferStart bool) error {
	var recoveryErr error
	if recoverer, ok := s.systemd.(interface {
		RecoverBPMJobs([]models.Job, bool) error
	}); ok {
		recoveryErr = recoverer.RecoverBPMJobs(jobs, deferStart)
	}
	s.mu.Lock()
	s.configured = true
	for _, job := range jobs {
		supervisor, err := ResolveJobSupervisor(job.SchemaVersion, job.Supervisor)
		if err != nil {
			s.mu.Unlock()
			return err
		}
		switch supervisor {
		case "bpm":
			s.systemdJobs[job.Name] = struct{}{}
		case "monit":
			s.monitJobs[job.Name] = ""
		}
	}
	s.mu.Unlock()
	return recoveryErr
}

func (s *compositeJobSupervisor) RemoveAllJobs() error {
	if err := s.monit.RemoveAllJobs(); err != nil {
		return err
	}
	if err := s.systemd.RemoveAllJobs(); err != nil {
		return err
	}
	s.mu.Lock()
	s.monitJobs = map[string]string{}
	s.systemdJobs = map[string]struct{}{}
	s.configured = true
	s.mu.Unlock()
	return nil
}

func (s *compositeJobSupervisor) Start() error {
	monit, systemd := s.hasSupervisors()
	if monit {
		if err := s.monit.Start(); err != nil {
			return err
		}
	}
	if systemd {
		return s.systemd.Start()
	}
	return nil
}
func (s *compositeJobSupervisor) Stop() error {
	monit, systemd := s.hasSupervisors()
	if monit {
		if err := s.monit.Stop(); err != nil {
			return err
		}
	}
	if systemd {
		return s.systemd.Stop()
	}
	return nil
}
func (s *compositeJobSupervisor) StopAndWait() error {
	monit, systemd := s.hasSupervisors()
	if monit {
		if err := s.monit.StopAndWait(); err != nil {
			return err
		}
	}
	if systemd {
		return s.systemd.StopAndWait()
	}
	return nil
}
func (s *compositeJobSupervisor) Unmonitor() error {
	monit, systemd := s.hasSupervisors()
	if monit {
		if err := s.monit.Unmonitor(); err != nil {
			return err
		}
	}
	if systemd {
		return s.systemd.Unmonitor()
	}
	return nil
}

// StartMonitJobs starts the Monit jobs after a reboot; systemd jobs are left
// to the reboot sequence.
func (s *compositeJobSupervisor) StartMonitJobs() error {
	if monit, _ := s.hasSupervisors(); !monit {
		return nil
	}
	return s.monit.(interface{ StartMonitJobs() error }).StartMonitJobs()
}

func (s *compositeJobSupervisor) StartBPMJobs() error {
	if _, systemd := s.hasSupervisors(); !systemd {
		return nil
	}
	return s.systemd.(bpmStarter).StartBPMJobs()
}

func (s *compositeJobSupervisor) WaitBPMJobsFirstTry(ctx context.Context) error {
	if _, systemd := s.hasSupervisors(); !systemd {
		return nil
	}
	return s.systemd.(bpmStarter).WaitBPMJobsFirstTry(ctx)
}

func (s *compositeJobSupervisor) Status() string {
	monit, systemd := s.hasSupervisors()
	if !s.isConfigured() {
		return "unknown"
	}
	if !monit && !systemd {
		return "running"
	}
	states := make([]string, 0, 2)
	if monit {
		states = append(states, s.monit.Status())
	}
	if systemd {
		states = append(states, s.systemd.Status())
	}
	for _, state := range states {
		if state == "failing" || state == "unknown" {
			return "failing"
		}
	}
	for _, state := range states {
		if state == "starting" {
			return "starting"
		}
	}
	for _, state := range states {
		if state == "stopped" {
			if len(states) == 1 || allStates(states, "stopped") {
				return "stopped"
			}
			return "failing"
		}
	}
	if allStates(states, "running") {
		return "running"
	}
	return "failing"
}

func (s *compositeJobSupervisor) RecoveryFailed() bool {
	if recovery, ok := s.systemd.(interface{ RecoveryFailed() bool }); ok {
		return recovery.RecoveryFailed()
	}
	return false
}

func (s *compositeJobSupervisor) Processes() ([]Process, error) {
	monit, systemd := s.hasSupervisors()
	var processes []Process
	if monit {
		items, err := s.monit.Processes()
		if err != nil {
			return nil, err
		}
		processes = append(processes, items...)
	}
	if systemd {
		items, err := s.systemd.Processes()
		if err != nil {
			return nil, err
		}
		processes = append(processes, items...)
	}
	return processes, nil
}
func (s *compositeJobSupervisor) MonitorJobFailures(handler JobFailureHandler) error {
	return s.MonitorJobFailuresUnless(handler, nil)
}

// MonitorJobFailuresUnless runs Monit's alert server and systemd's failure
// monitor side by side for the agent's lifetime, whatever jobs exist now:
// the agent calls it once at startup, before a fresh VM has jobs. Both serve
// until the agent exits; the first error is returned. planned suppresses
// systemd alerts (Monit has its own unmonitor state).
func (s *compositeJobSupervisor) MonitorJobFailuresUnless(handler JobFailureHandler, planned func() bool) error {
	errs := make(chan error, 2)
	go func() { errs <- s.monit.MonitorJobFailures(handler) }()
	go func() {
		if monitor, ok := s.systemd.(failureMonitor); ok {
			errs <- monitor.MonitorJobFailuresUnless(handler, planned)
			return
		}
		errs <- s.systemd.MonitorJobFailures(handler)
	}()
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			return err
		}
	}
	return nil
}
func (s *compositeJobSupervisor) HealthRecorder(string) {}

func (s *compositeJobSupervisor) hasSupervisors() (bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.monitJobs) > 0, len(s.systemdJobs) > 0
}
func (s *compositeJobSupervisor) isConfigured() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.configured
}
func allStates(states []string, expected string) bool {
	for _, state := range states {
		if state != expected {
			return false
		}
	}
	return len(states) > 0
}
