package fakes

import (
	"bufio"
	"fmt"
	"strings"
	"sync"

	fakesys "github.com/cloudfoundry/bosh-utils/system/fakes"
)

const (
	systemdUnitDirectory = "/run/systemd/system"
	systemdJobsTarget    = "bosh-jobs.target"
)

// UnitState is the part of a unit's state the agent reads.
type UnitState struct {
	ActiveState, SubState, Job, Result string
	NRestarts                          int
	MainPID                            int
}

// FakeSystemctl is a small stateful stand-in for systemctl behind the
// supervisor's RunCommand adapter. It tracks each unit's state, expands
// bosh-jobs.target from the Wants= lines the supervisor wrote, and answers
// the batched `show` query.
type FakeSystemctl struct {
	fs       *fakesys.FakeFileSystem
	mu       sync.Mutex
	units    map[string]UnitState
	commands []string

	// OnStart decides the state a started unit settles in; default active.
	OnStart func(unit string) UnitState
	// BeforeCommand runs before each command is applied.
	BeforeCommand func(command string)
	// AfterCommand runs after each command has produced its result.
	AfterCommand func(command string)
	// Fail makes commands starting with a key fail without effect.
	Fail map[string]error
}

func NewFakeSystemctl(fs *fakesys.FakeFileSystem) *FakeSystemctl {
	return &FakeSystemctl{fs: fs, units: map[string]UnitState{}, Fail: map[string]error{}}
}

func (f *FakeSystemctl) Set(unit string, state UnitState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.units[unit] = state
}

func (f *FakeSystemctl) State(unit string) UnitState {
	f.mu.Lock()
	defer f.mu.Unlock()
	if state, found := f.units[unit]; found {
		return state
	}
	return UnitState{ActiveState: "inactive", SubState: "dead"}
}

// Reboot models a VM reboot: every unit is gone (inactive, counters zeroed)
// and /run/systemd/system is empty again.
func (f *FakeSystemctl) Reboot() error {
	f.mu.Lock()
	f.units = map[string]UnitState{}
	f.commands = nil
	f.mu.Unlock()
	return f.fs.RemoveAll(systemdUnitDirectory)
}

func (f *FakeSystemctl) Commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.commands...)
}

// LifecycleCommands returns the start and stop commands, in order.
func (f *FakeSystemctl) LifecycleCommands() []string {
	var result []string
	for _, command := range f.Commands() {
		if strings.HasPrefix(command, "systemctl start") || strings.HasPrefix(command, "systemctl stop") {
			result = append(result, command)
		}
	}
	return result
}

func (f *FakeSystemctl) ClearCommands() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = nil
}

func (f *FakeSystemctl) expand(names []string) []string {
	var result []string
	for _, name := range names {
		if name != systemdJobsTarget {
			result = append(result, name)
			continue
		}
		contents, err := f.fs.ReadFileString(systemdUnitDirectory + "/" + systemdJobsTarget)
		if err != nil {
			continue
		}
		scanner := bufio.NewScanner(strings.NewReader(contents))
		for scanner.Scan() {
			if unit, ok := strings.CutPrefix(scanner.Text(), "Wants="); ok {
				result = append(result, unit)
			}
		}
	}
	return result
}

func (f *FakeSystemctl) RunCommand(name string, args ...string) (string, string, int, error) {
	command := strings.Join(append([]string{name}, args...), " ")
	defer func() {
		if f.AfterCommand != nil {
			f.AfterCommand(command)
		}
	}()
	if f.BeforeCommand != nil {
		f.BeforeCommand(command)
	}
	f.mu.Lock()
	f.commands = append(f.commands, command)
	for prefix, err := range f.Fail {
		if strings.HasPrefix(command, prefix) {
			f.mu.Unlock()
			return "", err.Error(), 1, err
		}
	}
	f.mu.Unlock()
	if name != "systemctl" || len(args) == 0 {
		return "", "", 0, nil
	}
	var names []string
	for i := 1; i < len(args); i++ {
		switch {
		case args[i] == "-p":
			i++
		case !strings.HasPrefix(args[i], "-"):
			names = append(names, args[i])
		}
	}
	switch args[0] {
	case "start":
		for _, unit := range f.expand(names) {
			current := f.State(unit)
			if current.ActiveState == "active" {
				continue
			}
			state := UnitState{ActiveState: "active", SubState: "running", NRestarts: current.NRestarts}
			if f.OnStart != nil {
				state = f.OnStart(unit)
			}
			f.Set(unit, state)
		}
	case "stop":
		for _, unit := range f.expand(names) {
			f.Set(unit, UnitState{ActiveState: "inactive", SubState: "dead", NRestarts: f.State(unit).NRestarts})
		}
	case "reset-failed":
		for _, unit := range f.expand(names) {
			state := f.State(unit)
			state.NRestarts = 0
			if state.ActiveState == "failed" {
				state.ActiveState, state.SubState = "inactive", "dead"
			}
			f.Set(unit, state)
		}
	case "show":
		var out strings.Builder
		for _, unit := range names {
			state := f.State(unit)
			fmt.Fprintf(&out, "Id=%s\nActiveState=%s\nSubState=%s\nJob=%s\nNRestarts=%d\nMainPID=%d\nResult=%s\n\n", unit, state.ActiveState, state.SubState, state.Job, state.NRestarts, state.MainPID, state.Result)
		}
		return out.String(), "", 0, nil
	}
	return "", "", 0, nil
}
