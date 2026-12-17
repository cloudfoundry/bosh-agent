//go:build !windows

package jobsupervisor

import (
	"testing"
	"time"
)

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
