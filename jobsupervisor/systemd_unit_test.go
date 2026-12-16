//go:build !windows

package jobsupervisor

import (
	"strings"
	"testing"
)

func TestGenerateSystemdUnit(t *testing.T) {
	processes := map[string]bpmProcess{
		"api":    {Name: "api", RestartsOnExit: []string{"worker"}},
		"worker": {Name: "worker"},
	}
	unit, err := generateSystemdUnit("api-job", processes["worker"], "/var/vcap/jobs/bpm/bin/bpm", []string{systemdUnitName("db", "db")}, processes)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{
		"Type=notify", "NotifyAccess=main", "TimeoutStartSec=5m0s", "KillMode=mixed",
		`ExecStart="/var/vcap/jobs/bpm/bin/bpm" run --systemd "api-job" -p "worker"`,
		`ExecStopPost="/var/vcap/jobs/bpm/bin/bpm" stop "api-job" -p "worker"`,
		"TimeoutStopSec=20s", "Restart=always", "RestartSec=10s", "StartLimitIntervalSec=0",
		"After=" + systemdUnitName("db", "db"),
		"PartOf=" + systemdUnitName("api-job", "api"),
	} {
		if !strings.Contains(unit, expected) {
			t.Errorf("generated unit does not contain %q:\n%s", expected, unit)
		}
	}

	checkerUnit, err := generateSystemdUnit("api-job", processes["api"], "/var/vcap/jobs/bpm/bin/bpm", nil, processes)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(checkerUnit, "PartOf="+systemdUnitName("api-job", "api")) {
		t.Errorf("checker unit must not depend on itself:\n%s", checkerUnit)
	}
}

func TestSystemdUnitNamesAreInjective(t *testing.T) {
	first := systemdUnitName("a-b", "c")
	second := systemdUnitName("a", "b-c")
	if first == second {
		t.Fatalf("different identities collided: %q", first)
	}
}
