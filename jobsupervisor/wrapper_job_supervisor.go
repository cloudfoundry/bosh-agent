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
	err := w.delegate.Start()
	w.HealthRecorder(w.delegate.Status())

	return err
}
func (w *wrapperJobSupervisor) Stop() error {
	err := w.delegate.Stop()
	w.HealthRecorder(w.delegate.Status())

	return err
}
func (w *wrapperJobSupervisor) StopAndWait() error {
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
func (w *wrapperJobSupervisor) Status() string {
	return w.delegate.Status()
}
func (w *wrapperJobSupervisor) Processes() ([]Process, error) {
	return w.delegate.Processes()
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
