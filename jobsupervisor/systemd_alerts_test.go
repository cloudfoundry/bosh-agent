//go:build !windows

package jobsupervisor_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"code.cloudfoundry.org/clock/fakeclock"
	boshlog "github.com/cloudfoundry/bosh-utils/logger"

	boshalert "github.com/cloudfoundry/bosh-agent/v2/agent/alert"
	"github.com/cloudfoundry/bosh-agent/v2/jobsupervisor"
	"github.com/cloudfoundry/bosh-agent/v2/jobsupervisor/fakes"
	fakesettings "github.com/cloudfoundry/bosh-agent/v2/settings/fakes"
)

type alertRecorder struct {
	mu     sync.Mutex
	alerts []boshalert.MonitAlert
}

type alertPlannedCapture struct {
	jobsupervisor.JobSupervisor
	planned chan func() bool
}

func (m *alertPlannedCapture) MonitorJobFailuresUnless(_ jobsupervisor.JobFailureHandler, planned func() bool) error {
	m.planned <- planned
	return nil
}

func (r *alertRecorder) handle(alert boshalert.MonitAlert) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.alerts = append(r.alerts, alert)
	return nil
}

// take returns "service: event/action" for each alert since the last take.
func (r *alertRecorder) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var result []string
	for _, alert := range r.alerts {
		result = append(result, alert.Service+": "+alert.Event+"/"+alert.Action)
	}
	r.alerts = nil
	return result
}

func (r *alertRecorder) last() boshalert.MonitAlert {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.alerts[len(r.alerts)-1]
}

func expectAlerts(t *testing.T, recorder *alertRecorder, want ...string) {
	t.Helper()
	if got := recorder.take(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("alerts = %q, want %q", got, want)
	}
}

func newAlertingLifecycle(t *testing.T) (*lifecycle, *alertRecorder, func()) {
	l := newLifecycle(t)
	l.running()
	recorder := &alertRecorder{}
	poll := jobsupervisor.NewSystemdFailurePoller(l.systemd, recorder.handle, nil)
	poll()
	expectAlerts(t, recorder)
	return l, recorder, poll
}

func TestSystemdAlertsACrashAndRecoveryBetweenTwoPollsOnce(t *testing.T) {
	l, recorder, poll := newAlertingLifecycle(t)

	// Crashed, waited RestartSec and became active again between two polls:
	// only the restart counter shows it.
	l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "active", SubState: "running", NRestarts: 1, MainPID: 42})
	poll()
	crash := recorder.last()
	expectAlerts(t, recorder, "api/web: does not exist/restart")
	if crash.Description != "process is not running" || crash.ID == "" {
		t.Fatalf("crash alert = %#v", crash)
	}
	if _, err := time.Parse(time.RFC1123Z, crash.Date); err != nil {
		t.Fatalf("alert date %q is not RFC1123Z like Monit's: %v", crash.Date, err)
	}
	// The agent's Monit adapter is what the Health Monitor sees.
	adapter := boshalert.NewMonitAdapter(crash, &fakesettings.FakeSettingsService{}, fakeclock.NewFakeClock(time.Now()))
	alert, err := adapter.Alert()
	if err != nil || adapter.IsIgnorable() || alert.Severity != boshalert.SeverityAlert || alert.Title != "api/web - does not exist - restart" || alert.Summary != "process is not running" {
		t.Fatalf("Health Monitor alert = %#v, %v (ignorable %v)", alert, err, adapter.IsIgnorable())
	}

	// A single healthy poll does not close the failure. Recovery is emitted
	// only after the unit remains healthy for the full recovery window.
	poll()
	expectAlerts(t, recorder)
	poll()
	expectAlerts(t, recorder)
}

func TestSystemdAlertsACrashLoopOnceAndAgainWhenSystemdGivesUp(t *testing.T) {
	l, recorder, poll := newAlertingLifecycle(t)
	l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "activating", SubState: "auto-restart", NRestarts: 1})
	poll()
	expectAlerts(t, recorder, "api/web: does not exist/restart")
	for restarts := 2; restarts <= 4; restarts++ {
		l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "activating", SubState: "start", NRestarts: restarts})
		poll()
		expectAlerts(t, recorder)
	}
	l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "failed", SubState: "failed", Result: "start-limit-hit", NRestarts: 4})
	poll()
	gaveUp := recorder.last()
	expectAlerts(t, recorder, "api/web: execution failed/alert")
	if !strings.Contains(gaveUp.Description, "start-limit-hit") {
		t.Fatalf("restart-limit alert = %#v", gaveUp)
	}
	if severity, _ := boshalert.NewMonitAdapter(gaveUp, &fakesettings.FakeSettingsService{}, nil).Severity(); severity != boshalert.SeverityAlert {
		t.Fatalf("restart-limit severity = %d", severity)
	}
	poll()
	expectAlerts(t, recorder)

	// A Director start resets the counter and the unit runs again.
	l.must(l.sup.Start())
	poll()
	expectAlerts(t, recorder)
}

func TestSystemdAlertsAttributeCheckerRestartsToTargets(t *testing.T) {
	l := newLifecycle(t)
	if err := l.fs.WriteFileString("/var/vcap/jobs/api/config/bpm.yml", `processes:
- name: web
- name: worker
- name: checker
  restarts_on_exit: [web, worker]
`); err != nil {
		t.Fatal(err)
	}
	l.running()
	recorder := &alertRecorder{}
	poll := jobsupervisor.NewSystemdFailurePoller(l.systemd, recorder.handle, nil)
	poll()
	expectAlerts(t, recorder)
	l.systemctl.Set("bosh-job-api.checker.service", fakes.UnitState{ActiveState: "active", SubState: "running", NRestarts: 1})
	poll()
	alert := recorder.last()
	expectAlerts(t, recorder, "api/web: does not exist/restart", "api/worker: does not exist/restart")
	if alert.Description != "restarted because its health check api/checker failed" {
		t.Fatalf("checker alert = %#v", alert)
	}
	adapter := boshalert.NewMonitAdapter(alert, &fakesettings.FakeSettingsService{}, fakeclock.NewFakeClock(time.Now()))
	if severity, _ := adapter.Severity(); severity != boshalert.SeverityAlert {
		t.Fatalf("checker alert severity = %d", severity)
	}
}

func TestSystemdAlertsAttributeCheckerFailuresToTargetsThatAreCheckers(t *testing.T) {
	l := newLifecycle(t)
	if err := l.fs.WriteFileString("/var/vcap/jobs/api/config/bpm.yml", `processes:
- name: web
- name: b
  restarts_on_exit: [web]
- name: a
  restarts_on_exit: [b]
`); err != nil {
		t.Fatal(err)
	}
	l.running()
	recorder := &alertRecorder{}
	poll := jobsupervisor.NewSystemdFailurePoller(l.systemd, recorder.handle, nil)
	poll()
	l.systemctl.Set("bosh-job-api.a.service", fakes.UnitState{ActiveState: "active", SubState: "running", NRestarts: 1})
	poll()
	expectAlerts(t, recorder, "api/b: does not exist/restart")
}

func TestSystemdAlertsCheckerAlreadyFailedWhenAgentStarts(t *testing.T) {
	l := newLifecycle(t)
	if err := l.fs.WriteFileString("/var/vcap/jobs/api/config/bpm.yml", `processes:
- name: web
- name: checker
  restarts_on_exit: [web]
`); err != nil {
		t.Fatal(err)
	}
	l.running()
	l.newAgent()
	l.recover(false)
	l.systemctl.Set("bosh-job-api.checker.service", fakes.UnitState{ActiveState: "failed", SubState: "failed", Result: "start-limit-hit", NRestarts: 4})
	recorder := &alertRecorder{}
	poll := jobsupervisor.NewSystemdFailurePoller(l.systemd, recorder.handle, nil)
	poll()
	expectAlerts(t, recorder, "api/web: does not exist/restart")
	poll()
	expectAlerts(t, recorder)
}

func TestSystemdAlertsSuppressFailureOnFirstPollAfterFastRebootSequence(t *testing.T) {
	l := newLifecycle(t)
	l.running()
	capture := &alertPlannedCapture{JobSupervisor: l.systemd, planned: make(chan func() bool, 1)}
	wrapper := jobsupervisor.NewWrapperJobSupervisor(capture, l.fs, l.dirs, boshlog.NewLogger(boshlog.LevelNone))
	if err := wrapper.MonitorJobFailures(func(boshalert.MonitAlert) error { return nil }); err != nil {
		t.Fatal(err)
	}
	planned := <-capture.planned
	recorder := &alertRecorder{}
	poll := jobsupervisor.NewSystemdFailurePoller(l.systemd, recorder.handle, planned)
	poll()
	expectAlerts(t, recorder)
	done := wrapper.(interface {
		StartRebootHooks(func(string) error) <-chan struct{}
	}).StartRebootHooks(func(script string) error {
		if script == "post-start" {
			l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "active", SubState: "running", NRestarts: 1})
		}
		return nil
	})
	<-done
	poll()
	expectAlerts(t, recorder)
	l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "active", SubState: "running", NRestarts: 2})
	poll()
	expectAlerts(t, recorder, "api/web: does not exist/restart")
}

func TestSystemdAlertsTargetCrashKeepsItsOwnDescription(t *testing.T) {
	l := newLifecycle(t)
	if err := l.fs.WriteFileString("/var/vcap/jobs/api/config/bpm.yml", `processes:
- name: web
- name: checker
  restarts_on_exit: [web]
`); err != nil {
		t.Fatal(err)
	}
	l.running()
	recorder := &alertRecorder{}
	poll := jobsupervisor.NewSystemdFailurePoller(l.systemd, recorder.handle, nil)
	poll()
	l.systemctl.Set("bosh-job-api.checker.service", fakes.UnitState{ActiveState: "active", SubState: "running", NRestarts: 1})
	l.systemctl.Set("bosh-job-api.web.service", fakes.UnitState{ActiveState: "active", SubState: "running", NRestarts: 1})
	poll()
	alert := recorder.last()
	expectAlerts(t, recorder, "api/web: does not exist/restart")
	if alert.Description != "process is not running" {
		t.Fatalf("target crash alert = %#v", alert)
	}
}

func TestSystemdAlertsACrashAfterAStartResetTheRestartCounter(t *testing.T) {
	l := newLifecycle(t)
	l.running()
	recorder := &alertRecorder{}
	poll := jobsupervisor.NewSystemdFailurePoller(l.systemd, recorder.handle, nil)
	l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "active", SubState: "running", NRestarts: 3})
	poll()
	expectAlerts(t, recorder) // past restarts at agent start aren't news
	// reset-failed zeroed the counter, then one crash before the next poll.
	l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "active", SubState: "running", NRestarts: 1})
	poll()
	expectAlerts(t, recorder, "api/web: does not exist/restart")
	// A reset with no crash is not one.
	poll()
	recorder.take()
	l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "active", SubState: "running", NRestarts: 0})
	poll()
	expectAlerts(t, recorder)
}

func TestSystemdAlertsNothingForPlannedStopsAndDrain(t *testing.T) {
	t.Run("Director stop", func(t *testing.T) {
		l, recorder, poll := newAlertingLifecycle(t)
		l.must(l.sup.Stop())
		l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "failed", SubState: "failed", Result: "timeout"})
		poll()
		expectAlerts(t, recorder)
		l.must(l.sup.Start())
		poll()
		expectAlerts(t, recorder)
	})
	t.Run("drain", func(t *testing.T) {
		l, recorder, poll := newAlertingLifecycle(t)
		l.must(l.sup.Unmonitor())
		l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "failed", SubState: "failed", Result: "exit-code"})
		l.systemctl.Set(workerUnit, fakes.UnitState{ActiveState: "inactive", SubState: "dead"})
		poll()
		expectAlerts(t, recorder)
	})
	t.Run("local stop", func(t *testing.T) {
		l, recorder, poll := newAlertingLifecycle(t)
		l.must(jobsupervisor.WriteLocalStop(l.fs, l.dirs, jobsupervisor.LocalStop{Job: "api", Processes: []string{"api/web"}}))
		l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "failed", SubState: "failed", Result: "timeout"})
		l.systemctl.Set(workerUnit, fakes.UnitState{ActiveState: "active", SubState: "running", NRestarts: 1})
		poll()
		expectAlerts(t, recorder, "worker/web: does not exist/restart")
	})
	t.Run("planned change such as the reboot sequence", func(t *testing.T) {
		l := newLifecycle(t)
		l.running()
		recorder := &alertRecorder{}
		planned := true
		poll := jobsupervisor.NewSystemdFailurePoller(l.systemd, recorder.handle, func() bool { return planned })
		poll()
		l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "activating", SubState: "auto-restart", NRestarts: 2})
		poll()
		expectAlerts(t, recorder)
		// Changes made while suppressed don't alert later.
		l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "active", SubState: "running", NRestarts: 2})
		poll()
		planned = false
		poll()
		expectAlerts(t, recorder)
		l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "active", SubState: "running", NRestarts: 3})
		poll()
		expectAlerts(t, recorder, "api/web: does not exist/restart")
	})
}

func TestSystemdAlertsRestartsMissedWhileSystemdWasUnreachable(t *testing.T) {
	l, recorder, poll := newAlertingLifecycle(t)
	l.systemctl.Fail["systemctl show"] = errors.New("Failed to connect to bus")
	l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "active", SubState: "running", NRestarts: 2})
	poll()
	expectAlerts(t, recorder)
	delete(l.systemctl.Fail, "systemctl show")
	poll()
	expectAlerts(t, recorder, "api/web: does not exist/restart")
}

func TestSystemdAlertsUnitsAlreadyFailingWhenTheAgentStarts(t *testing.T) {
	l := newLifecycle(t)
	l.running()
	l.newAgent()
	l.recover(false)
	l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "activating", SubState: "auto-restart", NRestarts: 4})
	l.systemctl.Set(workerUnit, fakes.UnitState{ActiveState: "active", SubState: "running", NRestarts: 7})
	recorder := &alertRecorder{}
	poll := jobsupervisor.NewSystemdFailurePoller(l.systemd, recorder.handle, nil)
	poll()
	expectAlerts(t, recorder, "api/web: does not exist/restart")
}

func TestSystemdFailureMonitorIsIdleWithoutUnits(t *testing.T) {
	l := newLifecycle(t)
	recorder := &alertRecorder{}
	poll := jobsupervisor.NewSystemdFailurePoller(l.systemd, recorder.handle, nil)
	poll()
	if commands := l.systemctl.Commands(); len(commands) != 0 {
		t.Fatalf("a VM without systemd jobs must not query systemd: %q", commands)
	}
	l.running()
	poll()
	l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "activating", SubState: "auto-restart", NRestarts: 1})
	l.must(l.sup.RemoveAllJobs())
	l.systemctl.ClearCommands()
	poll()
	if commands := l.systemctl.Commands(); len(commands) != 0 {
		t.Fatalf("removed jobs must not be polled: %q", commands)
	}
	expectAlerts(t, recorder)
}

func TestSystemdFailureMonitorLoopStopsWhenCancelled(t *testing.T) {
	l := newLifecycle(t)
	l.running()
	recorder := &alertRecorder{}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	baseline := make(chan struct{}, 1)
	var showCount atomic.Int32
	l.systemctl.AfterCommand = func(command string) {
		if strings.HasPrefix(command, "systemctl show") && showCount.Add(1) == 1 {
			baseline <- struct{}{}
		}
	}
	go func() {
		done <- jobsupervisor.MonitorSystemdJobFailures(ctx, l.systemd, recorder.handle, time.Millisecond)
	}()
	<-baseline
	l.systemctl.Set(apiUnit, fakes.UnitState{ActiveState: "active", SubState: "running", NRestarts: 1})
	deadline := time.Now().Add(5 * time.Second)
	for {
		recorder.mu.Lock()
		n := len(recorder.alerts)
		recorder.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("monitoring loop did not alert on a crash")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("monitoring loop kept running after cancellation")
	}
	if got := recorder.take(); got[0] != "api/web: does not exist/restart" {
		t.Fatalf("alerts = %q", got)
	}
}
