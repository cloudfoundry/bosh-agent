//go:build !windows

package jobsupervisor

import "testing"

func TestValidateBPMConfig(t *testing.T) {
	valid := bpmConfig{Processes: []bpmProcess{
		{Name: "api", RestartsOnExit: []string{"worker"}},
		{Name: "worker"},
	}}
	if err := validateBPMConfig(valid); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	for _, test := range []struct {
		name   string
		config bpmConfig
	}{
		{name: "empty process list", config: bpmConfig{}},
		{name: "duplicate name", config: bpmConfig{Processes: []bpmProcess{{Name: "api"}, {Name: "api"}}}},
		{name: "unknown restart target", config: bpmConfig{Processes: []bpmProcess{{Name: "check", RestartsOnExit: []string{"missing"}}}}},
		{name: "self restart target", config: bpmConfig{Processes: []bpmProcess{{Name: "check", RestartsOnExit: []string{"check"}}}}},
		{name: "restart cycle", config: bpmConfig{Processes: []bpmProcess{{Name: "a", RestartsOnExit: []string{"b"}}, {Name: "b", RestartsOnExit: []string{"a"}}}}},
		{name: "invalid process name", config: bpmConfig{Processes: []bpmProcess{{Name: "../bad"}}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := validateBPMConfig(test.config); err == nil {
				t.Fatal("expected invalid configuration to fail")
			}
		})
	}
}
