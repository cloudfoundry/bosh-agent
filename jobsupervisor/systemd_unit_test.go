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
		"Type=forking", "TimeoutStartSec=5m",
		`ExecStartPre=-"/var/vcap/jobs/bpm/bin/bpm" stop "api-job" -p "worker"`,
		`ExecStart="/var/vcap/jobs/bpm/bin/bpm" start --wait-ready "api-job" -p "worker"`,
		"PIDFile=/var/vcap/sys/run/bpm/api-job/worker.pid",
		"KillSignal=SIGTERM", "SuccessExitStatus=143",
		`ExecStopPost="/var/vcap/jobs/bpm/bin/bpm" stop "api-job" -p "worker"`,
		"TimeoutStopSec=20s", "Restart=always", "RestartSec=10s",
		"After=" + systemdUnitName("db", "db"),
		"PartOf=" + systemdUnitName("api-job", "api"),
	} {
		if !strings.Contains(unit, expected) {
			t.Errorf("generated unit does not contain %q:\n%s", expected, unit)
		}
	}
	for _, forbidden := range []string{"NotifyAccess=", "KillMode=", "Type=notify", "run --systemd"} {
		if strings.Contains(unit, forbidden) {
			t.Errorf("generated unit must not contain %q:\n%s", forbidden, unit)
		}
	}
	// systemd only accepts StartLimitIntervalSec= in [Unit]; in [Service] it is
	// ignored with an "Unknown key" warning and the default rate limit applies.
	unitSection, _, _ := strings.Cut(unit, "[Service]")
	if !strings.Contains(unitSection, "\nStartLimitIntervalSec=0\n") {
		t.Errorf("StartLimitIntervalSec=0 must be in the [Unit] section:\n%s", unit)
	}

	checkerUnit, err := generateSystemdUnit("api-job", processes["api"], "/var/vcap/jobs/bpm/bin/bpm", nil, processes)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(checkerUnit, "RestartSec=1s") {
		t.Errorf("checker unit should use a short restart delay:\n%s", checkerUnit)
	}
	if strings.Contains(checkerUnit, "PartOf="+systemdUnitName("api-job", "api")) {
		t.Errorf("checker unit must not depend on itself:\n%s", checkerUnit)
	}
}

func TestGenerateSystemdUnitShutdownSignal(t *testing.T) {
	processes := map[string]bpmProcess{"worker": {Name: "worker", ShutdownSignal: "INT"}}
	unit, err := generateSystemdUnit("api-job", processes["worker"], "/var/vcap/jobs/bpm/bin/bpm", nil, processes)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"KillSignal=SIGINT", "SuccessExitStatus=130"} {
		if !strings.Contains(unit, expected) {
			t.Errorf("generated unit does not contain %q:\n%s", expected, unit)
		}
	}
	for _, process := range []bpmProcess{{Name: "worker", ShutdownSignal: "TERM"}, {Name: "worker"}} {
		unit, err := generateSystemdUnit("api-job", process, "/var/vcap/jobs/bpm/bin/bpm", nil, map[string]bpmProcess{"worker": process})
		if err != nil {
			t.Fatal(err)
		}
		for _, expected := range []string{"KillSignal=SIGTERM", "SuccessExitStatus=143"} {
			if !strings.Contains(unit, expected) {
				t.Errorf("shutdown_signal %q: generated unit does not contain %q:\n%s", process.ShutdownSignal, expected, unit)
			}
		}
	}
	bad := bpmProcess{Name: "worker", ShutdownSignal: "KILL"}
	if _, err := generateSystemdUnit("api-job", bad, "/var/vcap/jobs/bpm/bin/bpm", nil, map[string]bpmProcess{"worker": bad}); err == nil {
		t.Error("expected an unsupported shutdown_signal to be rejected")
	}
}

func TestGenerateSystemdUnitPIDFileMatchesBPM(t *testing.T) {
	// bpm names the pid file <job>/<process>.pid without escaping, and
	// systemd expands % specifiers in PIDFile=.
	process := bpmProcess{Name: "web.v2_a-b"}
	unit, err := generateSystemdUnit("my%job", process, "/var/vcap/jobs/bpm/bin/bpm", nil, map[string]bpmProcess{process.Name: process})
	if err != nil {
		t.Fatal(err)
	}
	if want := "PIDFile=/var/vcap/sys/run/bpm/my%%job/web.v2_a-b.pid\n"; !strings.Contains(unit, want) {
		t.Errorf("generated unit does not contain %q:\n%s", want, unit)
	}
}

func TestGenerateSystemdUnitIsDeterministic(t *testing.T) {
	processes := map[string]bpmProcess{
		"target":   {Name: "target"},
		"checker1": {Name: "checker1", RestartsOnExit: []string{"target"}},
		"checker2": {Name: "checker2", RestartsOnExit: []string{"target"}},
		"checker3": {Name: "checker3", RestartsOnExit: []string{"target"}},
	}
	after := []string{systemdUnitName("z-dependency", "worker"), systemdUnitName("a-dependency", "worker")}
	want, err := generateSystemdUnit("api-job", processes["target"], "/usr/bin/bpm", after, processes)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		got, err := generateSystemdUnit("api-job", processes["target"], "/usr/bin/bpm", after, processes)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("unit contents changed on generation %d:\nfirst:\n%s\nnext:\n%s", i, want, got)
		}
	}
	afterA := strings.Index(want, "After=bosh-job-a-dependency.worker.service")
	afterZ := strings.Index(want, "After=bosh-job-z-dependency.worker.service")
	if afterA < 0 || afterZ < 0 || afterA > afterZ {
		t.Fatalf("After entries are not sorted:\n%s", want)
	}
}

func TestSystemdUnitNameEscapesComponentsUnambiguously(t *testing.T) {
	if got, want := systemdUnitName("api.v2", "worker\\pool"), `bosh-job-api\x2ev2.worker\x5cpool.service`; got != want {
		t.Fatalf("systemdUnitName() = %q, want %q", got, want)
	}
	if systemdUnitName("a.b", "c") == systemdUnitName("a", "b.c") {
		t.Fatal("component boundary was ambiguous")
	}
}

func TestSystemdUnitNamesAreInjective(t *testing.T) {
	first := systemdUnitName("a-b", "c")
	second := systemdUnitName("a", "b-c")
	if first == second {
		t.Fatalf("different identities collided: %q", first)
	}
}
