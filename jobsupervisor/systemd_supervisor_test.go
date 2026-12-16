//go:build !windows

package jobsupervisor

import (
	"strings"
	"testing"

	boshdir "github.com/cloudfoundry/bosh-agent/v2/settings/directories"
	boshlog "github.com/cloudfoundry/bosh-utils/logger"
	fakesys "github.com/cloudfoundry/bosh-utils/system/fakes"
)

func TestSystemdSupervisorGeneratesUnitsFromBPMConfig(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	runner := fakesys.NewFakeCmdRunner()
	runner.AddCmdResult("systemctl daemon-reload", fakesys.FakeCmdResult{Sticky: true})
	configPath := "/jobs/api/config/bpm.yml"
	if err := fs.WriteFileString(configPath, `processes:
- name: api
  executable: /package/api
  ready_timeout: 2m
- name: check
  executable: /package/check
  restarts_on_exit: [api]
`); err != nil {
		t.Fatal(err)
	}

	supervisor := NewSystemdJobSupervisor(fs, runner, boshlog.NewLogger(boshlog.LevelNone), boshdir.NewProvider("/var/vcap"))
	configurer, ok := supervisor.(interface {
		ConfigureBPMJob(string, int, string, []string) error
	})
	if !ok {
		t.Fatal("systemd supervisor does not accept explicit BPM job configuration")
	}
	if err := configurer.ConfigureBPMJob("api", 0, configPath, nil); err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Reload(); err != nil {
		t.Fatal(err)
	}

	apiUnit := "/run/systemd/system/" + systemdUnitName("api", "api")
	contents, err := fs.ReadFileString(apiUnit)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"TimeoutStartSec=2m", "PartOf=" + systemdUnitName("api", "check")} {
		if !strings.Contains(contents, expected) {
			t.Errorf("unit missing %q:\n%s", expected, contents)
		}
	}
	target, err := fs.ReadFileString("/run/systemd/system/bosh-jobs.target")
	if err != nil || !strings.Contains(target, "Wants="+systemdUnitName("api", "api")) {
		t.Fatalf("group target missing generated unit: %q, err=%v", target, err)
	}
	inventory, err := fs.ReadFileString("/var/vcap/data/bosh-agent/systemd-units.json")
	if err != nil || !strings.Contains(inventory, `"job":"api"`) || !strings.Contains(inventory, `"process":"api"`) {
		t.Fatalf("persisted inventory did not retain process identity: %q, err=%v", inventory, err)
	}
}
