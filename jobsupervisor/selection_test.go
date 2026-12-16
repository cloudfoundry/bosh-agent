package jobsupervisor

import (
	"strings"
	"testing"

	"github.com/cloudfoundry/bosh-agent/v2/agent/applier/models"
)

func TestResolveJobSupervisor(t *testing.T) {
	for _, test := range []struct {
		name, schemaVersion, configured, expected string
		wantError                                 bool
	}{
		{name: "legacy defaults to monit", expected: "monit"},
		{name: "v1 uses monit", schemaVersion: "1.2", expected: "monit"},
		{name: "v2 defaults to bpm", schemaVersion: "2.0", expected: "bpm"},
		{name: "explicit none", schemaVersion: "2.0", configured: "none", expected: "none"},
		{name: "explicit monit", schemaVersion: "2.0", configured: "monit", expected: "monit"},
		{name: "integer string normalizes", schemaVersion: "2", expected: "bpm"},
		{name: "unknown supervisor fails", schemaVersion: "2.0", configured: "systemd", wantError: true},
		{name: "future version fails", schemaVersion: "2.1", configured: "bpm", wantError: true},
		{name: "malformed version fails", schemaVersion: "2.x", wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			actual, err := ResolveJobSupervisor(test.schemaVersion, test.configured)
			if (err != nil) != test.wantError {
				t.Fatalf("ResolveJobSupervisor() error = %v, wantError %v", err, test.wantError)
			}
			if err == nil && actual != test.expected {
				t.Fatalf("ResolveJobSupervisor() = %q, want %q", actual, test.expected)
			}
		})
	}
}

func TestRebootHookJobsAreTheSchemaVersion2Jobs(t *testing.T) {
	jobs, err := RebootHookJobs([]models.Job{
		{Name: "legacy"},
		{Name: "legacy-explicit", SchemaVersion: "1.0", Supervisor: "monit"},
		{Name: "bpm", SchemaVersion: "2.0", Supervisor: "bpm"},
		{Name: "v2-monit", SchemaVersion: "2", Supervisor: "monit"},
		{Name: "utility", SchemaVersion: "2.0", Supervisor: "none"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, job := range jobs {
		names = append(names, job.Name)
	}
	if strings.Join(names, ",") != "bpm,v2-monit,utility" {
		t.Fatalf("reboot hook jobs = %v", names)
	}
	if _, err := RebootHookJobs([]models.Job{{Name: "bad", SchemaVersion: "x"}}); err == nil {
		t.Fatal("invalid schema_version must be rejected")
	}
}
