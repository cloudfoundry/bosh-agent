//go:build !windows

package jobsupervisor

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	boshalert "github.com/cloudfoundry/bosh-agent/v2/agent/alert"
)

// systemdAlertPoll matches Monit's 10s cycle on stemcells.
const systemdAlertPoll = 10 * time.Second

// Failure alerts for systemd jobs (Q8: polling).
//
// Every poll runs one batched `systemctl show` over the configured units and
// compares each unit with the previous poll. Alerts are MonitAlerts with the
// events, actions and descriptions Monit mails, so the agent's Monit adapter
// gives them Monit's severities and the Health Monitor sees the same titles
// ("<job>/<process> - <event> - <action>"):
//
//   - Crash: NRestarts grew (if it went down, a start's reset-failed zeroed
//     it, so the whole new count is new restarts), or the unit is waiting to
//     restart or retrying a start, and no failure is open for the unit:
//     "does not exist" / "restart", "process is not running" (severity
//     alert). Opens a failure. A crash and recovery between two polls still
//     alerts once, through NRestarts. A crash loop alerts once until it
//     recovers.
//   - Gave up: the unit entered failed (restart limit, failed stop):
//     "execution failed" / "alert" (severity alert), once per entry.
//   - Recovered: a failure is open and the unit is active with no restart
//     over a whole poll: "exists" / "alert". Monit's severity for this event
//     is "ignored", so as with Monit the Health Monitor doesn't receive it.
//
// Planned changes alert nothing: the Director's stop intent, a drain
// drop-in on the unit (Unmonitor), a local stop of the unit's job, or
// planned() (the wrapper's reboot sequence). Meanwhile baselines follow the
// units and open failures close silently, so the planned change doesn't
// alert afterwards either.
//
// When the query fails (systemd unreachable) the poll is skipped and the
// baselines kept: the next successful poll still sees restarts that happened
// meanwhile. The first poll after agent start takes baselines and alerts only
// units that are failing at that moment. Without units nothing is queried,
// and units of removed jobs are forgotten.
type systemdFailureMonitor struct {
	units map[string]*unitFailureState
}

type unitFailureState struct {
	restarts int
	failing  bool
	failed   bool
}

type unitObservation struct {
	active, sub, result string
	restarts, mainPID   int
}

var systemdAlertSequence atomic.Uint64

func newSystemdFailureMonitor() *systemdFailureMonitor {
	return &systemdFailureMonitor{units: map[string]*unitFailureState{}}
}

// MonitorJobFailures polls for failures until the agent exits, like Monit's
// alert server; with no units it queries nothing.
func (s *systemdJobSupervisor) MonitorJobFailures(handler JobFailureHandler) error {
	return s.MonitorJobFailuresUnless(handler, nil)
}

func (s *systemdJobSupervisor) MonitorJobFailuresUnless(handler JobFailureHandler, planned func() bool) error {
	return s.monitorJobFailures(context.Background(), handler, planned, systemdAlertPoll)
}

func (s *systemdJobSupervisor) monitorJobFailures(ctx context.Context, handler JobFailureHandler, planned func() bool, interval time.Duration) error {
	monitor := newSystemdFailureMonitor()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		s.pollJobFailures(monitor, handler, planned)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (s *systemdJobSupervisor) pollJobFailures(monitor *systemdFailureMonitor, handler JobFailureHandler, planned func() bool) {
	units := s.units()
	current := make(map[string]bool, len(units))
	for _, unit := range units {
		current[unit] = true
	}
	for unit := range monitor.units {
		if !current[unit] {
			delete(monitor.units, unit)
		}
	}
	if len(units) == 0 {
		return
	}
	observations, err := s.observeUnits(units)
	if err != nil {
		s.logger.Warn("systemdJobSupervisor", "Polling systemd units for failures: %s", err)
		return
	}
	allPlanned := DirectorStopped(s.fs, s.dirProvider) || planned != nil && planned()
	localStops := map[string]bool{}
	if stops, err := ReadLocalStops(s.fs, s.dirProvider); err == nil {
		for _, stop := range stops {
			for _, process := range stop.Processes {
				localStops[process] = true
			}
		}
	}
	for _, unit := range units {
		observation, found := observations[unit]
		if !found {
			continue
		}
		service := s.identity(unit)
		unitPlanned := allPlanned || localStops[service] ||
			s.fs.FileExists(filepath.Join(systemdUnitDirectory, unit+".d", "agent-drain.conf"))
		for _, alert := range monitor.observe(unit, service, observation, unitPlanned) {
			if err := handler(alert); err != nil {
				s.logger.Error("systemdJobSupervisor", "Handling failure alert for %s: %s", service, err)
			}
		}
	}
}

func (m *systemdFailureMonitor) observe(unit, service string, observation unitObservation, planned bool) []boshalert.MonitAlert {
	state, seen := m.units[unit]
	if planned {
		m.units[unit] = &unitFailureState{restarts: observation.restarts}
		return nil
	}
	if !seen {
		state = &unitFailureState{restarts: observation.restarts}
		m.units[unit] = state
	}
	newRestarts := 0
	if seen {
		newRestarts = observation.restarts - state.restarts
		if observation.restarts < state.restarts {
			newRestarts = observation.restarts
		}
	}
	failed := observation.active == "failed"
	crashing := newRestarts > 0 || strings.HasPrefix(observation.sub, "auto-restart") ||
		observation.active == "activating" && observation.restarts > 0

	var alerts []boshalert.MonitAlert
	switch {
	case failed && !state.failed:
		alerts = append(alerts, systemdAlert(service, "execution failed", "alert",
			fmt.Sprintf("process is not running and systemd stopped restarting it (result: %s)", observation.result)))
		state.failing = true
	case crashing && !state.failing:
		alerts = append(alerts, systemdAlert(service, "does not exist", "restart", "process is not running"))
		state.failing = true
	case state.failing && observation.active == "active" && newRestarts == 0:
		alerts = append(alerts, systemdAlert(service, "exists", "alert",
			fmt.Sprintf("process is running with pid %d", observation.mainPID)))
		state.failing = false
	}
	state.failed = failed
	state.restarts = observation.restarts
	return alerts
}

func systemdAlert(service, event, action, description string) boshalert.MonitAlert {
	now := time.Now()
	return boshalert.MonitAlert{
		ID:          fmt.Sprintf("%d.%d@bosh-agent.systemd", now.Unix(), systemdAlertSequence.Add(1)),
		Service:     service,
		Event:       event,
		Action:      action,
		Date:        now.Format(time.RFC1123Z),
		Description: description,
	}
}

// observeUnits reads the failure-relevant state of every unit in one query.
func (s *systemdJobSupervisor) observeUnits(units []string) (map[string]unitObservation, error) {
	args := []string{"show", "-p", "Id", "-p", "ActiveState", "-p", "SubState", "-p", "Result", "-p", "NRestarts", "-p", "MainPID"}
	stdout, _, _, err := s.runner.RunCommand("systemctl", append(args, units...)...)
	if err != nil {
		return nil, err
	}
	result := make(map[string]unitObservation, len(units))
	var current string
	for _, line := range strings.Split(stdout, "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if key == "Id" {
			current = value
			result[current] = unitObservation{}
			continue
		}
		observation := result[current]
		switch key {
		case "ActiveState":
			observation.active = value
		case "SubState":
			observation.sub = value
		case "Result":
			observation.result = value
		case "NRestarts":
			observation.restarts, _ = strconv.Atoi(value) //nolint:errcheck
		case "MainPID":
			observation.mainPID, _ = strconv.Atoi(value) //nolint:errcheck
		}
		result[current] = observation
	}
	return result, nil
}
