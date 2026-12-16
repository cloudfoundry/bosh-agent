package jobsupervisor

import (
	"encoding/json"
	"path/filepath"

	boshlog "github.com/cloudfoundry/bosh-utils/logger"
	"github.com/cloudfoundry/bosh-utils/system"

	"github.com/cloudfoundry/bosh-agent/v2/agent/applier/models"
	"github.com/cloudfoundry/bosh-agent/v2/settings/directories"
)

const wrapperJobSupervisorLogTag = "wrapperJobSupervisor"

type wrapperJobSupervisor struct {
	delegate    JobSupervisor
	fs          system.FileSystem
	dirProvider directories.Provider
	logger      boshlog.Logger
}

func NewWrapperJobSupervisor(delegate JobSupervisor, fs system.FileSystem, dirProvider directories.Provider, logger boshlog.Logger) JobSupervisor {
	wrapper := &wrapperJobSupervisor{
		delegate:    delegate,
		fs:          fs,
		dirProvider: dirProvider,
		logger:      logger,
	}
	if _, ok := delegate.(interface {
		ConfigureBPMJob(string, int, string, []string) error
	}); ok {
		return bpmConfigurableWrapper{wrapperJobSupervisor: wrapper}
	}
	return wrapper
}

type bpmConfigurableWrapper struct{ *wrapperJobSupervisor }

func (w bpmConfigurableWrapper) ConfigureBPMJob(name string, index int, path string, startsAfter []string) error {
	return w.delegate.(interface {
		ConfigureBPMJob(string, int, string, []string) error
	}).ConfigureBPMJob(name, index, path, startsAfter)
}

func (w *wrapperJobSupervisor) BeginJobConfiguration() {
	if delegate, ok := w.delegate.(interface{ BeginJobConfiguration() }); ok {
		delegate.BeginJobConfiguration()
	}
}

func (w *wrapperJobSupervisor) RecoverBPMJobs(jobs []models.Job) error {
	if recoverer, ok := w.delegate.(interface{ RecoverBPMJobs([]models.Job) error }); ok {
		return recoverer.RecoverBPMJobs(jobs)
	}
	return nil
}

func (w *wrapperJobSupervisor) Reload() error {
	return w.delegate.Reload()
}
func (w *wrapperJobSupervisor) Start() error {
	if err := ClearLocalStops(w.fs, w.dirProvider); err != nil {
		return err
	}
	err := w.delegate.Start()
	w.HealthRecorder(w.delegate.Status())

	return err
}
func (w *wrapperJobSupervisor) Stop() error {
	if err := ClearLocalStops(w.fs, w.dirProvider); err != nil {
		return err
	}
	err := w.delegate.Stop()
	w.HealthRecorder(w.delegate.Status())

	return err
}
func (w *wrapperJobSupervisor) StopAndWait() error {
	if err := ClearLocalStops(w.fs, w.dirProvider); err != nil {
		return err
	}
	return w.delegate.StopAndWait()
}
func (w *wrapperJobSupervisor) Unmonitor() error {
	err := w.delegate.Unmonitor()
	if err != nil {
		return err
	}

	w.HealthRecorder(w.delegate.Status())
	return err
}

// Status reports an instance with locally stopped jobs (bosh-job-ctl) as
// stopped while every other process is running; a starting or failing sibling
// still wins, and a Director stop takes precedence over local stops.
func (w *wrapperJobSupervisor) Status() string {
	stopped := w.locallyStoppedProcesses()
	if len(stopped) == 0 || DirectorStopped(w.fs, w.dirProvider) {
		return w.delegate.Status()
	}
	processes, err := w.delegate.Processes()
	if err != nil {
		return "unknown"
	}
	anyStopped, starting := false, false
	for _, process := range processes {
		switch {
		case isLocallyStopped(stopped, process):
			anyStopped = true
		case process.State == "running":
		case process.State == "starting":
			starting = true
		default:
			return "failing"
		}
	}
	if !anyStopped {
		return w.delegate.Status()
	}
	if starting {
		return "starting"
	}
	return "stopped"
}
func (w *wrapperJobSupervisor) Processes() ([]Process, error) {
	processes, err := w.delegate.Processes()
	if err != nil {
		return processes, err
	}
	stopped := w.locallyStoppedProcesses()
	if len(stopped) == 0 || DirectorStopped(w.fs, w.dirProvider) {
		return processes, nil
	}
	result := append([]Process(nil), processes...)
	for i := range result {
		if isLocallyStopped(stopped, result[i]) {
			result[i].State = "stopped"
		}
	}
	return result, nil
}

// isLocallyStopped is true for a process of a locally stopped job that is not
// running or starting; one that runs again is reported as it is.
func isLocallyStopped(stopped map[string]bool, process Process) bool {
	return stopped[process.Name] && process.State != "running" && process.State != "starting"
}

func (w *wrapperJobSupervisor) locallyStoppedProcesses() map[string]bool {
	stops, err := ReadLocalStops(w.fs, w.dirProvider)
	if err != nil {
		w.logger.Error(wrapperJobSupervisorLogTag, "Reading local job stops: %s", err)
		return nil
	}
	stopped := make(map[string]bool)
	for _, stop := range stops {
		for _, process := range stop.Processes {
			stopped[process] = true
		}
	}
	return stopped
}
func (w *wrapperJobSupervisor) AddJob(jobName string, jobIndex int, configPath string) error {
	return w.delegate.AddJob(jobName, jobIndex, configPath)
}
func (w *wrapperJobSupervisor) RemoveAllJobs() error {
	return w.delegate.RemoveAllJobs()
}
func (w *wrapperJobSupervisor) MonitorJobFailures(handler JobFailureHandler) error {
	return w.delegate.MonitorJobFailures(handler)
}

func (w *wrapperJobSupervisor) HealthRecorder(status string) {
	healthRaw, err := json.Marshal(Health{State: status})
	if err != nil {
		w.logger.Error(wrapperJobSupervisorLogTag, err.Error())
	}
	err = w.fs.WriteFile(filepath.Join(w.dirProvider.InstanceDir(), "health.json"), healthRaw)
	if err != nil {
		w.logger.Error(wrapperJobSupervisorLogTag, err.Error())
	}
}
