//go:build !windows

package jobsupervisor

import "testing"

func TestSystemdUnitStateDistinguishesQueuedStartFromStop(t *testing.T) {
	if !(systemdUnitState{active: "inactive", job: "42", jobType: "start"}).isStarting() {
		t.Fatal("queued start should be reported as starting")
	}
	if (systemdUnitState{active: "inactive", job: "43", jobType: "stop"}).isStarting() {
		t.Fatal("queued stop must not be reported as starting")
	}
}

func TestValidateBPMConfig(t *testing.T) {
	valid := bpmConfig{Processes: []bpmProcess{
		{Name: "api", RestartsOnExit: []string{"worker"}},
		{Name: "worker", ShutdownSignal: "INT"},
	}}
	if err := validateBPMConfig(valid); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	for _, test := range []struct {
		name   string
		config bpmConfig
	}{
		{name: "empty process list", config: bpmConfig{}},
		{name: "empty process name", config: bpmConfig{Processes: []bpmProcess{{Name: ""}}}},
		{name: "duplicate name", config: bpmConfig{Processes: []bpmProcess{{Name: "api"}, {Name: "api"}}}},
		{name: "unknown restart target", config: bpmConfig{Processes: []bpmProcess{{Name: "check", RestartsOnExit: []string{"missing"}}}}},
		{name: "self restart target", config: bpmConfig{Processes: []bpmProcess{{Name: "check", RestartsOnExit: []string{"check"}}}}},
		{name: "restart cycle", config: bpmConfig{Processes: []bpmProcess{{Name: "a", RestartsOnExit: []string{"b"}}, {Name: "b", RestartsOnExit: []string{"a"}}}}},
		{name: "invalid process name", config: bpmConfig{Processes: []bpmProcess{{Name: "../bad"}}}},
		{name: "invalid ready timeout", config: bpmConfig{Processes: []bpmProcess{{Name: "api", ReadyTimeout: "soon"}}}},
		{name: "unsupported shutdown signal", config: bpmConfig{Processes: []bpmProcess{{Name: "api", ShutdownSignal: "KILL"}}}},
		{name: "non-positive ready timeout", config: bpmConfig{Processes: []bpmProcess{{Name: "api", ReadyTimeout: "0s"}}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := validateBPMConfig(test.config); err == nil {
				t.Fatal("expected invalid configuration to fail")
			}
		})
	}
}
