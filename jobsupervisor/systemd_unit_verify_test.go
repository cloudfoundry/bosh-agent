//go:build !windows

package jobsupervisor_test

import (
	"os"
	"os/exec"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	. "github.com/cloudfoundry/bosh-agent/v2/jobsupervisor"
	boshdir "github.com/cloudfoundry/bosh-agent/v2/settings/directories"
	boshlog "github.com/cloudfoundry/bosh-utils/logger"
	fakesys "github.com/cloudfoundry/bosh-utils/system/fakes"
)

var _ = Describe("generated systemd units", func() {
	It("pass systemd-analyze verify", func() {
		analyze, err := exec.LookPath("systemd-analyze")
		if err != nil {
			Skip("systemd-analyze is not available")
		}

		fs := fakesys.NewFakeFileSystem()
		Expect(fs.WriteFileString("/jobs/db/config/bpm.yml", "processes:\n- name: database\n")).To(Succeed())
		Expect(fs.WriteFileString("/jobs/api/config/bpm.yml", `processes:
- name: server
  ready_timeout: 2m
- name: checker
  restarts_on_exit: [server]
`)).To(Succeed())
		runner := fakesys.NewFakeCmdRunner()
		runner.AddCmdResult("systemctl daemon-reload", fakesys.FakeCmdResult{Sticky: true})
		supervisor := NewSystemdJobSupervisor(fs, runner, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap"))
		configurer, ok := supervisor.(interface {
			ConfigureBPMJob(string, int, string, []string) error
		})
		Expect(ok).To(BeTrue())
		Expect(configurer.ConfigureBPMJob("db", 0, "/jobs/db/config/bpm.yml", nil)).To(Succeed())
		Expect(configurer.ConfigureBPMJob("api", 0, "/jobs/api/config/bpm.yml", []string{"db"})).To(Succeed())
		Expect(supervisor.Reload()).To(Succeed())

		directory := GinkgoT().TempDir()
		unitDirectory := filepath.Join(directory, "etc", "systemd", "system")
		Expect(os.MkdirAll(unitDirectory, 0755)).To(Succeed())
		stubBPMPath := filepath.Join(directory, "usr", "bin", "bpm")
		Expect(os.MkdirAll(filepath.Dir(stubBPMPath), 0755)).To(Succeed())
		Expect(os.WriteFile(stubBPMPath, []byte("#!/bin/sh\nexit 0\n"), 0755)).To(Succeed())

		unitNames := []string{
			"bosh-job-db.database.service",
			"bosh-job-api.server.service",
			"bosh-job-api.checker.service",
		}
		for _, name := range unitNames {
			contents, err := fs.ReadFileString(filepath.Join("/run/systemd/system", name))
			Expect(err).NotTo(HaveOccurred())
			if name == "bosh-job-api.checker.service" {
				Expect(contents).To(ContainSubstring("RestartSec=1s"))
			} else {
				Expect(contents).To(ContainSubstring("RestartSec=10s"))
			}
			Expect(os.WriteFile(filepath.Join(unitDirectory, name), []byte(contents), 0644)).To(Succeed())
		}
		target, err := fs.ReadFileString("/run/systemd/system/bosh-jobs.target")
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(unitDirectory, "bosh-jobs.target"), []byte(target), 0644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(unitDirectory, "sysinit.target"), []byte("[Unit]\nDescription=System initialization\n"), 0644)).To(Succeed())

		args := []string{"verify", "--root=" + directory, "--man=no"}
		for _, name := range unitNames {
			args = append(args, filepath.Join(unitDirectory, name))
		}
		output, err := exec.Command(analyze, args...).CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(output))
		Expect(string(output)).To(BeEmpty())
	})
})
