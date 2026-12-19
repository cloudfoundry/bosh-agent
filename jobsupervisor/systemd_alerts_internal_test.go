//go:build !windows

package jobsupervisor

import (
	"fmt"
	"strings"
	"testing"
	"time"

	boshalert "github.com/cloudfoundry/bosh-agent/v2/agent/alert"
	boshlog "github.com/cloudfoundry/bosh-utils/logger"
	fakesys "github.com/cloudfoundry/bosh-utils/system/fakes"

	boshdir "github.com/cloudfoundry/bosh-agent/v2/settings/directories"
)

type alertUnitState struct {
	active, sub, result string
	restarts            int
}

type alertSystemctl struct {
	fs    *fakesys.FakeFileSystem
	units map[string]alertUnitState
}

func (s *alertSystemctl) RunCommand(name string, args ...string) (string, string, int, error) {
	if name != "systemctl" || len(args) == 0 {
		return "", "", 0, nil
	}
	var units []string
	for i := 1; i < len(args); i++ {
		if args[i] == "-p" {
			i++
		} else if !strings.HasPrefix(args[i], "-") {
			units = append(units, args[i])
		}
	}
	switch args[0] {
	case "start":
		for _, unit := range units {
			if unit == "bosh-jobs.target" {
				contents, err := s.fs.ReadFileString("/run/systemd/system/bosh-jobs.target")
				if err != nil {
					return "", "", 1, err
				}
				for _, line := range strings.Split(contents, "\n") {
					if wanted, ok := strings.CutPrefix(line, "Wants="); ok {
						state := s.units[wanted]
						state.active, state.sub = "active", "running"
						s.units[wanted] = state
					}
				}
			}
			state := s.units[unit]
			state.active, state.sub = "active", "running"
			s.units[unit] = state
		}
	case "show":
		var output strings.Builder
		for _, unit := range units {
			state := s.units[unit]
			fmt.Fprintf(&output, "Id=%s\nActiveState=%s\nSubState=%s\nResult=%s\nNRestarts=%d\nMainPID=0\n\n", unit, state.active, state.sub, state.result, state.restarts)
		}
		return output.String(), "", 0, nil
	}
	return "", "", 0, nil
}

func TestSystemdFailureMonitorDoesNotCloseFailureBeforeRecoveryWindow(t *testing.T) {
	monitor := newSystemdFailureMonitor()
	now := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	monitor.now = func() time.Time { return now }
	if alerts := monitor.observe("api", "api/web", unitObservation{active: "active"}, false); len(alerts) != 0 {
		t.Fatalf("baseline alerts = %#v", alerts)
	}
	if alerts := monitor.observe("api", "api/web", unitObservation{active: "active", restarts: 1}, false); len(alerts) != 1 {
		t.Fatalf("failure alerts = %#v", alerts)
	}
	if alerts := monitor.observe("api", "api/web", unitObservation{active: "active", restarts: 2}, false); len(alerts) != 0 {
		t.Fatalf("failure closed before recovery window: %#v", alerts)
	}
	now = now.Add(30 * time.Second)
	if alerts := monitor.observe("api", "api/web", unitObservation{active: "activating", sub: "auto-restart", restarts: 2}, false); len(alerts) != 0 {
		t.Fatalf("repeated failure alerts = %#v", alerts)
	}
	if alerts := monitor.observe("api", "api/web", unitObservation{active: "active", restarts: 2}, false); len(alerts) != 0 {
		t.Fatalf("recovery restarted after failure alerts = %#v", alerts)
	}
	now = now.Add(systemdFailureRecoveryWindow - time.Second)
	if alerts := monitor.observe("api", "api/web", unitObservation{active: "active", restarts: 2}, false); len(alerts) != 0 {
		t.Fatalf("failure closed before 60 seconds healthy: %#v", alerts)
	}
	now = now.Add(time.Second)
	if alerts := monitor.observe("api", "api/web", unitObservation{active: "active", restarts: 2}, false); len(alerts) != 1 || alerts[0].Event != "exists" {
		t.Fatalf("recovery alerts at 60 seconds = %#v", alerts)
	}
	if alerts := monitor.observe("api", "api/web", unitObservation{active: "active", restarts: 3}, false); len(alerts) != 1 || alerts[0].Event != "does not exist" {
		t.Fatalf("next failure episode alerts = %#v", alerts)
	}
}

func TestSystemdFailureMonitorKeepsFailedBaselineDuringSuppression(t *testing.T) {
	monitor := newSystemdFailureMonitor()
	failed := unitObservation{active: "failed", result: "start-limit-hit", restarts: 2}
	if alerts := monitor.observe("api", "api/web", failed, true); len(alerts) != 0 {
		t.Fatalf("planned failure alerts = %#v", alerts)
	}
	if alerts := monitor.observe("api", "api/web", failed, false); len(alerts) != 0 {
		t.Fatalf("suppressed failure was replayed = %#v", alerts)
	}
	monitor.observe("api", "api/web", unitObservation{active: "active", restarts: 2}, false)
	if alerts := monitor.observe("api", "api/web", failed, false); len(alerts) != 1 || alerts[0].Event != "execution failed" {
		t.Fatalf("new failed entry alerts = %#v", alerts)
	}
}

func TestSystemdFailureMonitorReportsFirstObservedFailedCheckerOnce(t *testing.T) {
	monitor := newSystemdFailureMonitor()
	failed := unitObservation{active: "failed", result: "start-limit-hit", restarts: 4}
	if !monitor.observeChecker("checker", failed, false) {
		t.Fatal("first observation of a failed checker was not attributed")
	}
	if monitor.observeChecker("checker", failed, false) {
		t.Fatal("unchanged failed checker was attributed again")
	}
	monitor = newSystemdFailureMonitor()
	if !monitor.observeChecker("checker", unitObservation{active: "active", sub: "auto-restart", restarts: 4}, false) {
		t.Fatal("checker restart was not attributed")
	}
	if monitor.observeChecker("checker", failed, false) {
		t.Fatal("failed state repeated an already reported checker crash")
	}
}

func TestSystemdFailurePollCombinesCheckerFailureWithTargetRecovery(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	systemctl := &alertSystemctl{fs: fs, units: map[string]alertUnitState{}}
	dirs := boshdir.NewProvider("/var/vcap")
	config := "/var/vcap/jobs/api/config/bpm.yml"
	if err := fs.WriteFileString(config, "processes:\n- name: web\n- name: checker\n  restarts_on_exit: [web]\n"); err != nil {
		t.Fatal(err)
	}
	supervisor := NewSystemdJobSupervisor(fs, systemctl, boshlog.NewLogger(boshlog.LevelNone), dirs).(*systemdJobSupervisor)
	if err := supervisor.ConfigureBPMJob("api", 0, config, nil); err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Reload(); err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Start(); err != nil {
		t.Fatal(err)
	}
	monitor := newSystemdFailureMonitor()
	now := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	monitor.now = func() time.Time { return now }
	var alerts []string
	handler := func(alert boshalert.MonitAlert) error {
		alerts = append(alerts, alert.Service+": "+alert.Event+"/"+alert.Action)
		return nil
	}
	poll := func() { supervisor.pollJobFailures(monitor, handler, nil) }
	checkerUnit := systemdUnitName("api", "checker")
	webUnit := systemdUnitName("api", "web")
	poll()
	systemctl.units[checkerUnit] = alertUnitState{active: "active", sub: "running", restarts: 1}
	poll()
	if strings.Join(alerts, ",") != "api/web: does not exist/restart" {
		t.Fatalf("checker failure alerts = %q", alerts)
	}
	alerts = nil
	monitor.units[webUnit].healthySince = now.Add(-systemdFailureRecoveryWindow)
	systemctl.units[checkerUnit] = alertUnitState{active: "active", sub: "running", restarts: 2}
	poll()
	if len(alerts) != 0 {
		t.Fatalf("checker failure closed and reopened the target episode: %q", alerts)
	}
	if state := monitor.units[webUnit]; state == nil || !state.failing || !state.healthySince.IsZero() {
		t.Fatalf("target failure episode after checker failure = %#v", state)
	}
}
