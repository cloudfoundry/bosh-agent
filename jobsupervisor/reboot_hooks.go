package jobsupervisor

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"

	bosherr "github.com/cloudfoundry/bosh-utils/errors"
	boshsys "github.com/cloudfoundry/bosh-utils/system"

	boshdir "github.com/cloudfoundry/bosh-agent/v2/settings/directories"
)

var errRebootHooksCancelled = errors.New("reboot sequence cancelled by a Director action")

// bpmStarter is implemented by supervisors that run systemd jobs.
type bpmStarter interface {
	StartBPMJobs() error
	WaitBPMJobsFirstTry(ctx context.Context) error
}

// rebootHooks is one in-flight reboot sequence (Q6). Any Director lifecycle
// action cancels it: steps not yet begun never run, and a start is never
// issued after the action, because cancel and start take the same lock.
type rebootHooks struct {
	mu        sync.Mutex
	cancelled bool
	ctx       context.Context
	cancelCtx context.CancelFunc
	done      chan struct{}
}

func (h *rebootHooks) do(fn func() error) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cancelled {
		return errRebootHooksCancelled
	}
	return fn()
}

func (h *rebootHooks) cancel() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cancelled = true
	h.cancelCtx()
}

func (h *rebootHooks) inFlight() bool {
	select {
	case <-h.done:
		return false
	default:
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.cancelled
}

// DetectReboot compares the kernel boot ID with the one persisted on the data
// disk and records the current one. A missing persisted ID (fresh VM, or an
// agent that predates this) is not a reboot, so hooks never run unless a boot
// change is certain; an unreadable kernel boot ID (Windows) is ignored.
func DetectReboot(fs boshsys.FileSystem, dirProvider boshdir.Provider, bootIDPath string) (bool, error) {
	current, err := fs.ReadFileString(bootIDPath)
	if err != nil {
		return false, nil //nolint:nilerr
	}
	current = strings.TrimSpace(current)
	persistedPath := filepath.Join(dirProvider.DataDir(), "bosh-agent", "boot-id")
	rebooted := false
	if fs.FileExists(persistedPath) {
		persisted, err := fs.ReadFileString(persistedPath)
		if err != nil {
			return false, bosherr.WrapError(err, "Reading persisted boot ID")
		}
		rebooted = strings.TrimSpace(persisted) != current
	}
	if err := fs.MkdirAll(filepath.Dir(persistedPath), 0755); err != nil {
		return false, bosherr.WrapError(err, "Creating agent state directory")
	}
	if err := fs.WriteFileString(persistedPath, current); err != nil {
		return false, bosherr.WrapError(err, "Persisting boot ID")
	}
	return rebooted, nil
}

func rebootHooksFailedPath(dirProvider boshdir.Provider) string {
	return filepath.Join(dirProvider.DataDir(), "sys", "run", "bosh-agent", "reboot-hooks-failed")
}

func rebootHooksFailed(fs boshsys.FileSystem, dirProvider boshdir.Provider) bool {
	return fs.FileExists(rebootHooksFailedPath(dirProvider))
}

func clearRebootHooksFailure(fs boshsys.FileSystem, dirProvider boshdir.Provider) error {
	if err := fs.RemoveAll(rebootHooksFailedPath(dirProvider)); err != nil {
		return bosherr.WrapError(err, "Clearing reboot sequence failure")
	}
	return nil
}

// StartRebootHooks runs, in the background, pre-start for the reboot's jobs,
// then starts the systemd jobs and waits one full try per unit, then runs
// post-start. A failure stops the sequence and the instance reports failing
// until the next Director start or stop (the failure is kept in tmpfs, so a
// reboot clears it too). The returned channel closes when the sequence ends.
func (w *wrapperJobSupervisor) StartRebootHooks(runScript func(string) error) <-chan struct{} {
	ctx, cancel := context.WithCancel(context.Background())
	hooks := &rebootHooks{ctx: ctx, cancelCtx: cancel, done: make(chan struct{})}
	w.rebootMu.Lock()
	w.reboot = hooks
	w.rebootMu.Unlock()
	go func() {
		defer close(hooks.done)
		defer cancel()
		err := w.runRebootHooks(hooks, runScript)
		if err == nil || errors.Is(err, errRebootHooksCancelled) {
			w.logger.Info(wrapperJobSupervisorLogTag, "Reboot sequence finished: %v", err)
			return
		}
		w.logger.Error(wrapperJobSupervisorLogTag, "Reboot sequence failed: %s", err)
		recordErr := hooks.do(func() error {
			if err := w.fs.MkdirAll(filepath.Dir(rebootHooksFailedPath(w.dirProvider)), 0750); err != nil {
				return err
			}
			return w.fs.WriteFileString(rebootHooksFailedPath(w.dirProvider), err.Error())
		})
		if recordErr != nil && !errors.Is(recordErr, errRebootHooksCancelled) {
			w.logger.Error(wrapperJobSupervisorLogTag, "Recording reboot sequence failure: %s", recordErr)
		}
	}()
	return hooks.done
}

func (w *wrapperJobSupervisor) runRebootHooks(hooks *rebootHooks, runScript func(string) error) error {
	notCancelled := func() error { return nil }
	if err := hooks.do(notCancelled); err != nil {
		return err
	}
	if err := runScript("pre-start"); err != nil {
		return bosherr.WrapError(err, "Running pre-start after reboot")
	}
	if starter, ok := w.delegate.(bpmStarter); ok {
		if err := hooks.do(starter.StartBPMJobs); err != nil {
			return err
		}
		if err := starter.WaitBPMJobsFirstTry(hooks.ctx); err != nil {
			if hooks.do(notCancelled) != nil {
				return errRebootHooksCancelled
			}
			return bosherr.WrapError(err, "Starting jobs after reboot")
		}
	}
	if err := hooks.do(notCancelled); err != nil {
		return err
	}
	if err := runScript("post-start"); err != nil {
		return bosherr.WrapError(err, "Running post-start after reboot")
	}
	return nil
}

// cancelRebootHooks is called by every Director lifecycle action.
func (w *wrapperJobSupervisor) cancelRebootHooks() {
	w.rebootMu.Lock()
	hooks := w.reboot
	w.rebootMu.Unlock()
	if hooks != nil {
		hooks.cancel()
	}
}

func (w *wrapperJobSupervisor) rebootHooksInFlight() bool {
	w.rebootMu.Lock()
	hooks := w.reboot
	w.rebootMu.Unlock()
	return hooks != nil && hooks.inFlight()
}
