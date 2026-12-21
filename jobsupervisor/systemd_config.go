//go:build !windows

package jobsupervisor

import (
	"fmt"
	"regexp"
	"time"
)

var bpmProcessNamePattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

func validateBPMConfig(config bpmConfig) error {
	if len(config.Processes) == 0 {
		return fmt.Errorf("config/bpm.yml must declare at least one process")
	}
	processes := make(map[string]bpmProcess, len(config.Processes))
	for _, process := range config.Processes {
		if !bpmProcessNamePattern.MatchString(process.Name) {
			return fmt.Errorf("invalid BPM process name %q", process.Name)
		}
		if _, found := processes[process.Name]; found {
			return fmt.Errorf("duplicate BPM process name %q", process.Name)
		}
		if process.ReadyTimeout != "" {
			timeout, err := time.ParseDuration(process.ReadyTimeout)
			if err != nil || timeout <= 0 {
				return fmt.Errorf("process %q has invalid ready_timeout %q", process.Name, process.ReadyTimeout)
			}
		}
		if _, _, err := shutdownSignalUnitSettings(process); err != nil {
			return err
		}
		processes[process.Name] = process
	}
	for _, process := range config.Processes {
		for _, target := range process.RestartsOnExit {
			if target == process.Name {
				return fmt.Errorf("process %q cannot restart itself", process.Name)
			}
			if _, found := processes[target]; !found {
				return fmt.Errorf("process %q restarts unknown process %q", process.Name, target)
			}
		}
	}
	states := make(map[string]uint8, len(processes))
	var visit func(string) error
	visit = func(name string) error {
		if states[name] == 1 {
			return fmt.Errorf("restarts_on_exit cycle includes process %q", name)
		}
		if states[name] == 2 {
			return nil
		}
		states[name] = 1
		for _, target := range processes[name].RestartsOnExit {
			if err := visit(target); err != nil {
				return err
			}
		}
		states[name] = 2
		return nil
	}
	for name := range processes {
		if err := visit(name); err != nil {
			return err
		}
	}
	return nil
}
