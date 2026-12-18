package jobsupervisor

import (
	"encoding/json"
	"path/filepath"
	"sync"

	boshlog "github.com/cloudfoundry/bosh-utils/logger"
	"github.com/cloudfoundry/bosh-utils/system"

	"github.com/cloudfoundry/bosh-agent/v2/agent/applier/models"
	"github.com/cloudfoundry/bosh-agent/v2/settings/directories"
)

const wrapperJobSupervisorLogTag = "wrapperJobSupervisor"

type wrapperJobSupervisor struct {
	delegate        JobSupervisor
	fs              system.FileSystem
	dirProvider     directories.Provider
	logger          boshlog.Logger
	rebootMu        sync.Mutex
	reboot          *rebootHooks
	monitoredReboot *rebootHooks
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

func (w *wrapperJobSupervisor) RecoverBPMJobs(jobs []models.Job, deferStart bool) error {
	if recoverer, ok := w.delegate.(interface {
		RecoverBPMJobs([]models.Job, bool) error
	}); ok {
		return recoverer.RecoverBPMJobs(jobs, deferStart)
	}
	return nil
}

// StartMonitJobs starts the delegate's Monit jobs after a reboot. It isn't a
// Director action, so it leaves stop state alone.
func (w *wrapperJobSupervisor) StartMonitJobs() error {
	if starter, ok := w.delegate.(interface{ StartMonitJobs() error }); ok {
		return starter.StartMonitJobs()
	}
	return nil
}

func (w *wrapperJobSupervisor) Reload() error {
	w.cancelRebootHooks()
	return w.delegate.Reload()
}
func (w *wrapperJobSupervisor) Start() error {
	if err := w.beginDirectorLifecycleAction(); err != nil {
		return err
	}
	err := w.delegate.Start()
	if err == nil {
		if err = w.fs.RemoveAll(filepath.Join(w.dirProvider.MonitDir(), "stopped")); err == nil {
			err = w.fs.RemoveAll(SystemdStopIntentPath(w.dirProvider))
		}
	}
	w.HealthRecorder(w.delegate.Status())

	return err
}
func (w *wrapperJobSupervisor) Stop() error {
	if err := w.beginDirectorLifecycleAction(); err != nil {
		return err
	}
	err := w.delegate.Stop()
	w.HealthRecorder(w.delegate.Status())

	return err
}
func (w *wrapperJobSupervisor) StopAndWait() error {
	if err := w.beginDirectorLifecycleAction(); err != nil {
		return err
	}
	return w.delegate.StopAndWait()
}

// beginDirectorLifecycleAction runs before a Director start or stop: it
// cancels an in-flight reboot sequence and clears local stops and a failed
// reboot sequence, which the Director's action supersedes.
func (w *wrapperJobSupervisor) beginDirectorLifecycleAction() error {
	w.cancelRebootHooks()
	if err := clearRebootHooksFailure(w.fs, w.dirProvider); err != nil {
		return err
	}
	return ClearLocalStops(w.fs, w.dirProvider)
}

func (w *wrapperJobSupervisor) Unmonitor() error {
	w.cancelRebootHooks()
	err := w.delegate.Unmonitor()
	if err != nil {
		return err
	}

	w.HealthRecorder(w.delegate.Status())
	return err
}

// Status is the instance's aggregate status over desired state (the committed
// jobs, Director stop intent, local stops) and observed state. The API strings
// are unchanged; anything unknown, failing or partially stopped never reads
// running. First match wins:
//
//	desired / observed                                   status
//	reboot sequence in flight                            starting
//	reboot sequence failed, no Director stop             failing
//	no jobs configured since agent start                 unknown  (composite)
//	supervisor query failed                              unknown  (Monit) / failing (systemd, composite)
//	any process failing, unknown or crash-restarted      failing
//	any process starting (first attempt)                 starting
//	Director stop, every process stopped                 stopped
//	Director stop, jobs removed by apply (no processes)  stopped
//	Director stop, only some processes stopped           failing
//	local stops, every other process running             stopped
//	no Director stop, a process stopped                  failing  (systemd: inactive without intent)
//	every process running                                running
//	jobs configured, none supervised                     running
//
// The supervisor delegates apply the per-process rules (systemd:
// systemdJobSupervisor.Status; mixed: compositeJobSupervisor.Status).
func (w *wrapperJobSupervisor) Status() string {
	if w.rebootHooksInFlight() {
		return "starting"
	}
	directorStopped := DirectorStopped(w.fs, w.dirProvider)
	if rebootHooksFailed(w.fs, w.dirProvider) && !directorStopped {
		return "failing"
	}
	if recovery, ok := w.delegate.(interface{ RecoveryFailed() bool }); ok && recovery.RecoveryFailed() {
		return "failing"
	}
	stopped := w.locallyStoppedProcesses()
	if len(stopped) == 0 || directorStopped {
		return w.delegateStatus(directorStopped)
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

// delegateStatus is the delegate's status, except that a Director-stopped
// instance whose jobs the apply step removed (no processes until the next
// start configures them) is stopped rather than running.
func (w *wrapperJobSupervisor) delegateStatus(directorStopped bool) string {
	status := w.delegate.Status()
	if status != "running" || !directorStopped {
		return status
	}
	processes, err := w.delegate.Processes()
	if err != nil {
		return "unknown"
	}
	if len(processes) == 0 {
		return "stopped"
	}
	return status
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
	w.cancelRebootHooks()
	return w.delegate.RemoveAllJobs()
}

// failureMonitor is a supervisor whose failure alerts can be held while a
// planned change runs.
type failureMonitor interface {
	MonitorJobFailuresUnless(handler JobFailureHandler, planned func() bool) error
}

// MonitorJobFailures holds systemd failure alerts while the reboot sequence
// (Q6) starts the jobs: it is a planned start, and its failures are reported
// through the instance status.
func (w *wrapperJobSupervisor) MonitorJobFailures(handler JobFailureHandler) error {
	if monitor, ok := w.delegate.(failureMonitor); ok {
		return monitor.MonitorJobFailuresUnless(handler, w.rebootHooksPlanned)
	}
	return w.delegate.MonitorJobFailures(handler)
}

// rebootHooksPlanned covers the poll that first sees a sequence, even if it
// finished between polls.
func (w *wrapperJobSupervisor) rebootHooksPlanned() bool {
	w.rebootMu.Lock()
	defer w.rebootMu.Unlock()
	hooks := w.reboot
	if hooks == nil {
		return false
	}
	if hooks != w.monitoredReboot {
		w.monitoredReboot = hooks
		return true
	}
	return hooks.inFlight()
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
