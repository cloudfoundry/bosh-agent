package logstarprovider

import (
	"fmt"
	"path/filepath"
	"strings"

	bosherr "github.com/cloudfoundry/bosh-utils/errors"
)

const (
	systemdUnitDir = "/run/systemd/system"
	// systemdJournalMaxBytes caps the journal export; with --since and
	// --lines it keeps the logs tarball bounded.
	systemdJournalMaxBytes = 16 << 20
)

// systemdDiagnostics writes supervisor and BPM diagnostics for the VM's
// systemd jobs (supervisor: bpm) into a temporary directory, for `bosh logs
// --agent`: a bounded journal export of the job units, BPM's workload scopes
// and the grouping target (where `bpm run --systemd` errors and unit
// failures land), the units' state, the generated unit files and drop-ins,
// and the agent's unit inventory, stop intent, local stops and reboot
// sequence state. It returns "" on a VM without systemd jobs. Commands that
// fail are recorded in the files rather than failing the fetch.
func (l logsTarProvider) systemdDiagnostics() (string, error) {
	units, err := l.fs.Glob(filepath.Join(systemdUnitDir, "bosh-job-*.service"))
	if err != nil || len(units) == 0 {
		return "", nil
	}
	names := make([]string, 0, len(units)+1)
	for _, unit := range units {
		names = append(names, filepath.Base(unit))
	}
	names = append(names, "bosh-jobs.target")

	files := map[string]string{
		"journal.log": tailLines(l.output("journalctl", "--no-pager", "--output=short-iso-precise", "--since=-48h", "--lines=20000",
			"--unit=bosh-job-*", "--unit=bosh-jobs.target", "--unit=*bpm*.scope"), systemdJournalMaxBytes),
		"show.txt": l.output("systemctl", append([]string{"show", "--no-pager",
			"-p", "Id", "-p", "ActiveState", "-p", "SubState", "-p", "Result", "-p", "NRestarts", "-p", "MainPID",
			"-p", "ExecMainStatus", "-p", "ActiveEnterTimestamp", "-p", "ControlGroup"}, names...)...),
		"status.txt": l.output("systemctl", append([]string{"status", "--no-pager", "--full", "--lines=0"}, names...)...),
	}
	agentState := filepath.Join(l.settingsDir.DataDir(), "bosh-agent")
	agentRun := filepath.Join(l.settingsDir.DataDir(), "sys", "run", "bosh-agent")
	for _, source := range []struct{ pattern, root, dest string }{
		{filepath.Join(systemdUnitDir, "bosh-job-*.service"), systemdUnitDir, "units"},
		{filepath.Join(systemdUnitDir, "bosh-job-*.service.d", "*.conf"), systemdUnitDir, "units"},
		{filepath.Join(systemdUnitDir, "bosh-jobs.target"), systemdUnitDir, "units"},
		{filepath.Join(agentState, "systemd-*"), agentState, "state"},
		{filepath.Join(agentRun, "*"), agentRun, "run"},
		{filepath.Join(agentRun, "*", "*"), agentRun, "run"},
	} {
		matches, err := l.fs.Glob(source.pattern)
		if err != nil {
			continue
		}
		for _, match := range matches {
			contents, err := l.fs.ReadFileString(match)
			if err != nil {
				continue // a directory, or removed meanwhile
			}
			relative, err := filepath.Rel(source.root, match)
			if err != nil {
				continue
			}
			files[filepath.Join(source.dest, relative)] = contents
		}
	}

	dir, err := l.fs.TempDir("bosh-agent-systemd-diagnostics")
	if err != nil {
		return "", bosherr.WrapError(err, "Creating systemd job diagnostics directory")
	}
	write := func(path, contents string) error {
		if err := l.fs.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		if err := l.fs.WriteFileString(path, contents); err != nil {
			return err
		}
		return l.fs.Chmod(path, 0600)
	}
	for name, contents := range files {
		if err := write(filepath.Join(dir, name), contents); err != nil {
			_ = l.fs.RemoveAll(dir) //nolint:errcheck
			return "", bosherr.WrapErrorf(err, "Writing systemd job diagnostics %s", name)
		}
	}
	return dir, nil
}

// output is a command's stdout; when it fails without output, the failure.
// systemctl status exits non-zero for inactive units but still reports them.
func (l logsTarProvider) output(name string, args ...string) string {
	stdout, stderr, _, err := l.runner.RunCommand(name, args...)
	if err != nil && stdout == "" {
		return fmt.Sprintf("# %s %s: %s\n%s", name, strings.Join(args, " "), err, stderr)
	}
	return stdout
}

// tailLines keeps the whole lines in the last max bytes of s.
func tailLines(s string, max int) string {
	if len(s) <= max {
		return s
	}
	tail := s[len(s)-max:]
	if newline := strings.IndexByte(tail, '\n'); newline >= 0 {
		tail = tail[newline+1:]
	}
	return fmt.Sprintf("# truncated to the last %d bytes\n", max) + tail
}
