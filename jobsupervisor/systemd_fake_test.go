//go:build !windows

package jobsupervisor

import (
	"bufio"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	fakesys "github.com/cloudfoundry/bosh-utils/system/fakes"
)

// fakeSystemd is a small stateful stand-in for systemctl: it tracks each
// unit's ActiveState/SubState/NRestarts, expands bosh-jobs.target from the
// Wants= lines the supervisor wrote, and answers the batched `show` query.
type fakeSystemd struct {
	fs       *fakesys.FakeFileSystem
	mu       sync.Mutex
	units    map[string]*fakeUnit
	commands []string
	// onStart decides the state a unit settles in when started; default active.
	onStart func(unit string) fakeUnit
	fail    map[string]error
}

type fakeUnit struct {
	active, sub, job string
	restarts         int
}

func newFakeSystemd(fs *fakesys.FakeFileSystem) *fakeSystemd {
	return &fakeSystemd{fs: fs, units: map[string]*fakeUnit{}, fail: map[string]error{}}
}

func (f *fakeSystemd) set(unit string, state fakeUnit) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.units[unit] = &state
}

func (f *fakeSystemd) state(unit string) fakeUnit {
	f.mu.Lock()
	defer f.mu.Unlock()
	if u, found := f.units[unit]; found {
		return *u
	}
	return fakeUnit{active: "inactive", sub: "dead"}
}

func (f *fakeSystemd) expand(names []string) []string {
	var result []string
	for _, name := range names {
		if name != systemdJobsTarget {
			result = append(result, name)
			continue
		}
		contents, err := f.fs.ReadFileString(filepath.Join(systemdUnitDirectory, systemdJobsTarget))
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

func (f *fakeSystemd) RunCommand(name string, args ...string) (string, string, int, error) {
	command := strings.Join(append([]string{name}, args...), " ")
	f.mu.Lock()
	f.commands = append(f.commands, command)
	for prefix, err := range f.fail {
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
	for _, arg := range args[1:] {
		if !strings.HasPrefix(arg, "-") && arg != "Id" && arg != "ActiveState" && arg != "SubState" && arg != "Job" && arg != "NRestarts" {
			names = append(names, arg)
		}
	}
	switch args[0] {
	case "start":
		for _, unit := range f.expand(names) {
			state := fakeUnit{active: "active", sub: "running"}
			if f.onStart != nil {
				state = f.onStart(unit)
			}
			f.set(unit, state)
		}
	case "stop":
		for _, unit := range f.expand(names) {
			current := f.state(unit)
			f.set(unit, fakeUnit{active: "inactive", sub: "dead", restarts: current.restarts})
		}
	case "reset-failed":
		for _, unit := range f.expand(names) {
			current := f.state(unit)
			current.restarts = 0
			if current.active == "failed" {
				current.active, current.sub = "inactive", "dead"
			}
			f.set(unit, current)
		}
	case "show":
		var out strings.Builder
		for _, unit := range names {
			state := f.state(unit)
			fmt.Fprintf(&out, "Id=%s\nActiveState=%s\nSubState=%s\nJob=%s\nNRestarts=%d\n\n", unit, state.active, state.sub, state.job, state.restarts)
		}
		return out.String(), "", 0, nil
	}
	return "", "", 0, nil
}

func (f *fakeSystemd) lifecycleCommands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var result []string
	for _, command := range f.commands {
		if strings.HasPrefix(command, "systemctl start") || strings.HasPrefix(command, "systemctl stop") {
			result = append(result, command)
		}
	}
	return result
}
