//go:build !windows

package logstarprovider

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	boshcmd "github.com/cloudfoundry/bosh-utils/fileutil"
	fakecmd "github.com/cloudfoundry/bosh-utils/fileutil/fakes"
	fakesys "github.com/cloudfoundry/bosh-utils/system/fakes"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	boshdirs "github.com/cloudfoundry/bosh-agent/v2/settings/directories"
)

// snapshotCopier records the systemd diagnostics as they are when the logs
// are copied; the provider removes them afterwards.
type snapshotCopier struct {
	*fakecmd.FakeCopier
	fs       *fakesys.FakeFileSystem
	paths    []string
	snapshot map[string]string
	modes    map[string]os.FileMode
}

func (c *snapshotCopier) FilteredMultiCopyToTemp(dirs []boshcmd.DirToCopy, filters []string) (string, error) {
	for _, dir := range dirs {
		if dir.Prefix != "systemd-jobs" {
			continue
		}
		for _, path := range c.paths {
			fullPath := filepath.Join(dir.Dir, path)
			if contents, err := c.fs.ReadFileString(fullPath); err == nil {
				c.snapshot[path] = contents
			}
			if info, err := c.fs.Stat(fullPath); err == nil {
				c.modes[path] = info.Mode().Perm()
			}
		}
	}
	return c.FakeCopier.FilteredMultiCopyToTemp(dirs, filters)
}

var _ = Describe("systemd job diagnostics", func() {
	const (
		journal = "journalctl --no-pager --output=short-iso-precise --since=-48h --lines=20000 --unit=bosh-job-* --unit=bosh-jobs.target --unit=*bpm*.scope"
		show    = "systemctl show --no-pager -p Id -p ActiveState -p SubState -p Result -p NRestarts -p MainPID -p ExecMainStatus -p ActiveEnterTimestamp -p ControlGroup bosh-job-api.web.service bosh-jobs.target"
		status  = "systemctl status --no-pager --full --lines=0 bosh-job-api.web.service bosh-jobs.target"
	)
	var (
		fs       *fakesys.FakeFileSystem
		runner   *fakesys.FakeCmdRunner
		copier   *snapshotCopier
		provider LogsTarProvider
		written  []string
	)

	write := func(path, contents string) {
		Expect(fs.WriteFileString(path, contents)).To(Succeed())
		written = append(written, path)
	}

	BeforeEach(func() {
		fs = fakesys.NewFakeFileSystem()
		fs.TempDirDir = "/tmp/systemd-diagnostics"
		written = nil
		fs.GlobStub = func(pattern string) ([]string, error) {
			var matches []string
			for _, path := range written {
				if ok, err := filepath.Match(pattern, path); err == nil && ok {
					matches = append(matches, path)
				}
			}
			return matches, nil
		}
		runner = fakesys.NewFakeCmdRunner()
		copier = &snapshotCopier{FakeCopier: fakecmd.NewFakeCopier(), fs: fs, snapshot: map[string]string{}, modes: map[string]os.FileMode{}, paths: []string{
			"journal.log", "show.txt", "status.txt",
			"units/bosh-job-api.web.service", "units/bosh-job-api.web.service.d/agent-drain.conf", "units/bosh-jobs.target",
			"state/systemd-units.json", "state/systemd-units-loaded.json", "state/systemd-stopped",
			"run/local-stops/api.json", "run/reboot-hooks-failed",
		}}
		provider = NewLogsTarProvider(fakecmd.NewFakeCompressor(), copier, boshdirs.NewProvider("/fake/dir"), fs, runner)
	})

	Context("on a VM with systemd jobs", func() {
		var journalOutput string

		BeforeEach(func() {
			journalOutput = "unknown flag: --wait-ready\n"
			write("/run/systemd/system/bosh-job-api.web.service", "[Service]\nExecStart=bpm start --wait-ready\n")
			write("/run/systemd/system/bosh-job-api.web.service.d/agent-drain.conf", "[Service]\nRestart=no\n")
			write("/run/systemd/system/bosh-jobs.target", "[Unit]\nWants=bosh-job-api.web.service\n")
			write("/run/systemd/system/unrelated.service", "[Service]\n")
			write("/fake/dir/data/bosh-agent/systemd-units.json", `{"bosh-job-api.web.service":{"job":"api","process":"web"}}`)
			write("/fake/dir/data/bosh-agent/systemd-units-loaded.json", `{}`)
			write("/fake/dir/data/bosh-agent/systemd-stopped", "stopped")
			write("/fake/dir/data/bosh-agent/settings.json", "secret")
			write("/fake/dir/data/sys/run/bosh-agent/local-stops/api.json", `{"job":"api"}`)
			write("/fake/dir/data/sys/run/bosh-agent/reboot-hooks-failed", "pre-start failed")
		})

		JustBeforeEach(func() {
			runner.AddCmdResult(journal, fakesys.FakeCmdResult{Stdout: journalOutput})
			runner.AddCmdResult(show, fakesys.FakeCmdResult{Stdout: "Id=bosh-job-api.web.service\nNRestarts=3\n"})
			runner.AddCmdResult(status, fakesys.FakeCmdResult{Stdout: "bosh-job-api.web.service - failed\n", ExitStatus: 3, Error: errors.New("exit status 3")})
		})

		It("adds a bounded journal export, unit state, unit files and agent state to agent logs", func() {
			_, err := provider.Get("agent", []string{})
			Expect(err).NotTo(HaveOccurred())

			Expect(copier.FilteredMultiCopyToTempDirs).To(ContainElement(boshcmd.DirToCopy{Dir: "/tmp/systemd-diagnostics", Prefix: "systemd-jobs"}))
			Expect(copier.snapshot).To(Equal(map[string]string{
				"journal.log":                    "unknown flag: --wait-ready\n",
				"show.txt":                       "Id=bosh-job-api.web.service\nNRestarts=3\n",
				"status.txt":                     "bosh-job-api.web.service - failed\n",
				"units/bosh-job-api.web.service": "[Service]\nExecStart=bpm start --wait-ready\n",
				"units/bosh-job-api.web.service.d/agent-drain.conf": "[Service]\nRestart=no\n",
				"units/bosh-jobs.target":                            "[Unit]\nWants=bosh-job-api.web.service\n",
				"state/systemd-units.json":                          `{"bosh-job-api.web.service":{"job":"api","process":"web"}}`,
				"state/systemd-units-loaded.json":                   `{}`,
				"state/systemd-stopped":                             "stopped",
				"run/local-stops/api.json":                          `{"job":"api"}`,
				"run/reboot-hooks-failed":                           "pre-start failed",
			}))
			for path := range copier.snapshot {
				Expect(copier.modes[path]).To(Equal(os.FileMode(0600)), path)
			}
			Expect(fs.FileExists("/tmp/systemd-diagnostics")).To(BeFalse())
		})

		It("returns a chmod error before copying diagnostics", func() {
			fs.ChmodErr = errors.New("chmod failed")
			_, err := provider.Get("agent", []string{})
			Expect(err).To(MatchError(ContainSubstring("chmod failed")))
			Expect(copier.FilteredMultiCopyToTempDirs).To(BeEmpty())
			Expect(fs.FileExists("/tmp/systemd-diagnostics")).To(BeFalse())
		})

		Context("with a journal export over the size cap", func() {
			BeforeEach(func() {
				journalOutput = "old\n" + strings.Repeat("x", systemdJournalMaxBytes) + "\nnewest\n"
			})

			It("keeps only its most recent lines", func() {
				_, err := provider.Get("agent", []string{})
				Expect(err).NotTo(HaveOccurred())

				Expect(len(copier.snapshot["journal.log"])).To(BeNumerically("<=", systemdJournalMaxBytes+100))
				Expect(copier.snapshot["journal.log"]).To(HavePrefix("# truncated"))
				Expect(copier.snapshot["journal.log"]).To(HaveSuffix("\nnewest\n"))
				Expect(copier.snapshot["journal.log"]).NotTo(ContainSubstring("old\n"))
			})
		})

		It("leaves job and system logs alone", func() {
			_, err := provider.Get("job,system", []string{})
			Expect(err).NotTo(HaveOccurred())
			for _, dir := range copier.FilteredMultiCopyToTempDirs {
				Expect(dir.Prefix).NotTo(Equal("systemd-jobs"))
			}
			Expect(runner.RunCommands).To(BeEmpty())
		})
	})

	It("collects nothing on a VM without systemd jobs", func() {
		write("/run/systemd/system/unrelated.service", "[Service]\n")
		_, err := provider.Get("agent", []string{})
		Expect(err).NotTo(HaveOccurred())
		Expect(copier.FilteredMultiCopyToTempDirs).To(HaveLen(1))
		Expect(runner.RunCommands).To(BeEmpty())
	})
})
