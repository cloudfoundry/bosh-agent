//go:build !windows

package jobsupervisor_test

import (
	"testing"

	"github.com/cloudfoundry/bosh-agent/v2/jobsupervisor"
	"github.com/cloudfoundry/bosh-agent/v2/jobsupervisor/fakes"
	boshlog "github.com/cloudfoundry/bosh-utils/logger"
)

func TestCompositeSupervisorTracksRegistrationByIdentity(t *testing.T) {
	monit := fakes.NewFakeJobSupervisor()
	systemd := fakes.NewFakeJobSupervisor()
	monit.StatusStatus = "running"
	systemd.StatusStatus = "running"
	composite := jobsupervisor.NewCompositeJobSupervisor(monit, systemd, boshlog.NewLogger(boshlog.LevelNone))
	if got := composite.Status(); got != "unknown" {
		t.Fatalf("unconfigured composite must not infer health from empty registrations, got %q", got)
	}
	if err := composite.AddJob("api", 0, "/jobs/api/monit"); err != nil {
		t.Fatal(err)
	}
	if err := composite.AddJob("api", 0, "/jobs/api/monit"); err != nil {
		t.Fatal(err)
	}
	if len(monit.AddJobArgs) != 1 {
		t.Fatalf("same registration was duplicated: %#v", monit.AddJobArgs)
	}
	if got := composite.Status(); got != "running" {
		t.Fatalf("registered delegate status was not reported: got %q", got)
	}
}
