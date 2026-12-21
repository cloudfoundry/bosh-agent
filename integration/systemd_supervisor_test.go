package integration_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/cloudfoundry/bosh-agent/v2/agent/action"
	"github.com/cloudfoundry/bosh-agent/v2/agentclient/applyspec"
	"github.com/cloudfoundry/bosh-agent/v2/integration"
	"github.com/cloudfoundry/bosh-agent/v2/settings"
)

const systemdIntegrationFlag = "BOSH_SYSTEMD_INTEGRATION"

// Reboot coverage stays out of this suite: its harness expects the agent SSH endpoint to remain
// available while each spec runs and does not provision or reconnect a rebooted VM.
var _ = Describe("systemd-supervised jobs", Label("systemd-supervisor"), func() {
	BeforeEach(func() {
		if os.Getenv(systemdIntegrationFlag) != "1" {
			Skip("set BOSH_SYSTEMD_INTEGRATION=1 on a VM with systemd 259 and a BPM with start --wait-ready")
		}
		Expect(testEnvironment.GetServiceManager()).To(Equal(integration.SERVICE_MANAGER_SYSTEMD))
		_, err := testEnvironment.RunCommand("sudo rm -f /var/vcap/bosh/spec.json")
		Expect(err).NotTo(HaveOccurred())
		output, err := testEnvironment.RunCommand("bpm start --help 2>&1")
		Expect(err).NotTo(HaveOccurred())
		Expect(output).To(ContainSubstring("--wait-ready"))

		Expect(testEnvironment.AttachDevice("/dev/sdh", 128, 2)).To(Succeed())
		Expect(testEnvironment.CreateSettingsFile(settings.Settings{
			Blobstore: settings.Blobstore{Type: "local", Options: map[string]interface{}{"blobstore_path": "ignored"}},
			Disks:     settings.Disks{Ephemeral: "/dev/sdh"},
		})).To(Succeed())
	})

	JustBeforeEach(func() {
		Expect(testEnvironment.WaitForAgent()).To(Succeed())
		_, err := testEnvironment.RunCommand("sudo mkdir -p /var/vcap/data /var/vcap/packages/bpm/bin && sudo install -m 0755 /var/vcap/bosh/bpm-bin/runc /var/vcap/packages/bpm/bin/runc && sudo install -m 0755 /var/vcap/bosh/bpm-bin/tini /var/vcap/packages/bpm/bin/tini")
		Expect(err).NotTo(HaveOccurred())
		Expect(testEnvironment.CreateBlobFromAsset("systemd-supervisor/rendered.tgz", "systemd-templates")).To(Succeed())
	})

	JustAfterEach(func() {
		if CurrentSpecReport().Failed() {
			output, err := testEnvironment.RunCommand("sudo systemctl status bosh-jobs.target bosh-job-db.db.service bosh-job-web.server.service bosh-job-web.worker.service bosh-job-web.stubborn.service --no-pager --full || true; sudo systemctl show bosh-jobs.target bosh-job-db.db.service bosh-job-web.server.service bosh-job-web.worker.service bosh-job-web.stubborn.service -p Id -p ActiveState -p SubState -p PartOf -p Wants -p Requires -p After -p BindsTo -p NRestarts -p MainPID || true; sudo journalctl -u bosh-job-db.db.service -u bosh-job-web.server.service -u bosh-job-web.worker.service -u bosh-job-web.stubborn.service -n 40 --no-pager || true")
			Expect(err).NotTo(HaveOccurred())
			GinkgoWriter.Printf("systemd job units after failed spec:\n%s", output)
			output, err = testEnvironment.RunCommand("sudo stat -c '%A %U:%G %n' /var/vcap/data /var/vcap/data/db /var/vcap/data/web /var/vcap/data/systemd-supervisor 2>&1 || true; sudo cat /var/vcap/data/systemd-supervisor/events.log 2>&1 || true; sudo find /var/vcap/sys/log/db /var/vcap/sys/log/web -maxdepth 1 -type f -print -exec tail -n 40 {} \\; 2>&1 || true; sudo tail -n 120 /var/vcap/bosh/log/current 2>&1 || true; sudo journalctl -u bosh-agent.service -n 100 --no-pager || true")
			Expect(err).NotTo(HaveOccurred())
			GinkgoWriter.Printf("systemd fixture filesystem and logs after failed spec:\n%s", output)
		}
	})

	It("starts v2 jobs in dependency order and waits for ready checks", func() {
		applySystemdJobs("db", "web")

		startResult := make(chan error, 1)
		go func() { startResult <- testEnvironment.AgentClient.Start() }()
		var startErr error
		startFinished := false

		Eventually(func() bool {
			if !startFinished {
				select {
				case startErr = <-startResult:
					startFinished = true
				default:
				}
			}
			if startFinished {
				Expect(startErr).To(Succeed())
			}
			_, err := testEnvironment.RunCommand("sudo test -f /var/vcap/data/web/server.started")
			return err == nil
		}, time.Minute, time.Second).Should(BeTrue())
		state, err := testEnvironment.AgentClient.GetState()
		Expect(err).NotTo(HaveOccurred())
		if state.JobState != "starting" {
			output, err := testEnvironment.RunCommand("sudo systemctl status bosh-jobs.target bosh-job-db.db.service bosh-job-web.server.service bosh-job-web.worker.service bosh-job-web.stubborn.service --no-pager --full || true; sudo journalctl -u bosh-job-db.db.service -u bosh-job-web.server.service -u bosh-job-web.worker.service -u bosh-job-web.stubborn.service -n 30 --no-pager || true")
			Expect(err).NotTo(HaveOccurred())
			GinkgoWriter.Printf("systemd units after start returned job state %q:\n%s", state.JobState, output)
		}
		Expect(state.JobState).To(Equal("starting"))
		Eventually(func() bool {
			return remoteFileContains("/var/vcap/data/systemd-supervisor/events.log", "start web/server db_ready_at_start=yes")
		}, time.Minute, time.Second).Should(BeTrue())
		output, err := remoteCommand("systemctl show bosh-job-web.server.service -p ActiveState --value")
		Expect(err).NotTo(HaveOccurred())
		Expect(output).To(Equal("activating\n"))

		Eventually(func() string {
			output, err := remoteCommand("systemctl show bosh-job-web.server.service -p ActiveState --value")
			if err != nil {
				return ""
			}
			return output
		}, time.Minute, time.Second).Should(Equal("active\n"))
		if !startFinished {
			startErr = <-startResult
		}
		Expect(startErr).To(Succeed())
		state, err = testEnvironment.AgentClient.GetState()
		Expect(err).NotTo(HaveOccurred())
		Expect(state.JobState).To(Equal("running"))
	})

	It("drains before stopping and stops dependent jobs before their dependencies", func() {
		applySystemdJobs("db", "web")
		Expect(testEnvironment.AgentClient.Start()).To(Succeed())
		Eventually(func() bool {
			return remoteFileContains("/var/vcap/data/systemd-supervisor/events.log", "start web/server")
		}, time.Minute, time.Second).Should(BeTrue())

		_, err := testEnvironment.AgentClient.Drain("shutdown")
		Expect(err).NotTo(HaveOccurred())
		Expect(testEnvironment.AgentClient.Stop()).To(Succeed())

		events, err := testEnvironment.RunCommand("sudo cat /var/vcap/data/systemd-supervisor/events.log")
		Expect(err).NotTo(HaveOccurred())
		Expect(events).To(ContainSubstring("drain web"))
		Expect(strings.Index(events, "stop web/")).To(BeNumerically("<", strings.Index(events, "stop db/")))
	})

	It("recovers a killed BPM workload with one process", func() {
		applySystemdJobs("db")
		Expect(testEnvironment.AgentClient.Start()).To(Succeed())
		waitForUnitActive("bosh-job-db.db.service")
		_, err := testEnvironment.RunCommand("sudo systemctl kill --kill-who=main --signal=KILL bosh-job-db.db.service")
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() string {
			output, err := testEnvironment.RunCommand("sudo systemctl show bosh-job-db.db.service -p ActiveState -p NRestarts")
			if err != nil {
				return ""
			}
			return output
		}, 45*time.Second, time.Second).Should(And(ContainSubstring("ActiveState=active\n"), MatchRegexp(`NRestarts=[1-9]`)))
		output, err := testEnvironment.RunCommand("sudo pgrep -fc '^/bin/bash /var/vcap/jobs/db/bin/proc'")
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(output)).To(Equal("1"))
	})

	It("supports bosh-job-ctl stop, start, and force with combined Monit and BPM state", func() {
		applySystemdJobs("db", "legacy")
		Expect(testEnvironment.AgentClient.Start()).To(Succeed())
		waitForUnitActive("bosh-job-db.db.service")

		_, err := testEnvironment.RunCommand("sudo /var/vcap/bosh/bin/bosh-job-ctl stop db")
		Expect(err).NotTo(HaveOccurred())
		output, err := remoteCommand("systemctl show bosh-job-db.db.service -p ActiveState --value")
		Expect(err).NotTo(HaveOccurred())
		Expect(output).To(Equal("inactive\n"))
		_, err = testEnvironment.RunCommand("sudo /var/vcap/bosh/bin/bosh-job-ctl start db")
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() string {
			output, err := remoteCommand("systemctl show bosh-job-db.db.service -p ActiveState --value")
			if err != nil {
				return ""
			}
			return output
		}, time.Minute, time.Second).Should(Equal("active\n"))

		state, err := testEnvironment.AgentClient.GetState()
		Expect(err).NotTo(HaveOccurred())
		Expect(state.JobState).To(Equal("running"))
		var stateResponse systemdStateResponse
		err = testEnvironment.AgentClient.AgentRequest.Send("get_state", []interface{}{}, &stateResponse)
		Expect(err).NotTo(HaveOccurred())
		Expect(fmt.Sprint(stateResponse.Value.Processes)).To(ContainSubstring("db/db"))
		Expect(fmt.Sprint(stateResponse.Value.Processes)).To(ContainSubstring("legacy"))

		Expect(testEnvironment.AgentClient.Stop()).To(Succeed())
		output, err = testEnvironment.RunCommand("sudo /var/vcap/bosh/bin/bosh-job-ctl start db")
		Expect(err).To(HaveOccurred())
		Expect(output).To(ContainSubstring("--force"))
		_, err = testEnvironment.RunCommand("sudo /var/vcap/bosh/bin/bosh-job-ctl start --force db")
		Expect(err).NotTo(HaveOccurred())
		state, err = testEnvironment.AgentClient.GetState()
		Expect(err).NotTo(HaveOccurred())
		Expect(state.JobState).To(Equal("failing"))
	})
})

func applySystemdJobs(jobNames ...string) {
	templates := make([]applyspec.Blob, 0, len(jobNames))
	for _, name := range jobNames {
		template := applyspec.Blob{Name: name, Version: "integration", BlobstoreID: "systemd-templates"}
		if name != "legacy" {
			template.Supervisor = "bpm"
			template.SchemaVersion = "2.0"
		}
		if name == "web" {
			template.StartsAfter = []string{"db"}
		}
		templates = append(templates, template)
	}

	err := testEnvironment.AgentClient.Apply(applyspec.ApplySpec{
		ConfigurationHash: "systemd-supervisor-integration",
		NodeID:            "systemd-integration-agent",
		AvailabilityZone:  "integration",
		Deployment:        "systemd-integration",
		Name:              "systemd-integration/0",
		Job:               applyspec.Job{Name: "systemd-integration", Templates: templates},
		RenderedTemplatesArchive: applyspec.RenderedTemplatesArchiveSpec{
			BlobstoreID: "systemd-templates",
			SHA1:        "ddfe7109bc1bd39e9187c6d5df9d358fe3335209",
		},
	})
	Expect(err).NotTo(HaveOccurred())
	Expect(testEnvironment.AgentClient.RunScript("pre-start", map[string]interface{}{})).To(Succeed())
	_, err = testEnvironment.RunCommand("sudo install -d -o vcap -g vcap /var/vcap/data/systemd-supervisor")
	Expect(err).NotTo(HaveOccurred())
}

// Start() does not block, and a forking unit stays "activating" until bpm start --wait-ready
// returns, so there is no main process to signal or stop cleanly before then.
func waitForUnitActive(unit string) {
	Eventually(func() string {
		output, err := remoteCommand("systemctl show " + unit + " -p ActiveState --value")
		if err != nil {
			return ""
		}
		return output
	}, time.Minute, time.Second).Should(Equal("active\n"))
}

func remoteCommand(command string) (string, error) {
	return testEnvironment.RunCommand("sudo " + command)
}

func remoteFileContains(path, content string) bool {
	output, err := testEnvironment.RunCommand("sudo cat " + filepath.Clean(path))
	return err == nil && strings.Contains(output, content)
}

type systemdStateResponse struct {
	Value     action.GetStateV1ApplySpec
	Exception *struct{ Message string }
}

func (r *systemdStateResponse) Unmarshal(message []byte) error {
	return json.Unmarshal(message, r)
}

func (r *systemdStateResponse) ServerError() error {
	if r.Exception != nil {
		return fmt.Errorf("agent returned error: %s", r.Exception.Message)
	}
	return nil
}
