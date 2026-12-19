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

func TestResolveStartsAfter(t *testing.T) {
	bpm := func(name string, startsAfter ...string) models.Job {
		return models.Job{Name: name, SchemaVersion: "2.0", Supervisor: "bpm", StartsAfter: startsAfter}
	}
	for _, test := range []struct {
		name      string
		jobs      []models.Job
		want      map[string][]string
		wantError string
	}{
		{
			name: "keeps systemd dependencies in declared order",
			jobs: []models.Job{bpm("director", "postgres", "bosh-dns"), bpm("postgres"), bpm("bosh-dns")},
			want: map[string][]string{"director": {"postgres", "bosh-dns"}},
		},
		{
			name: "drops jobs absent from the instance",
			jobs: []models.Job{bpm("director", "bosh-dns", "postgres"), bpm("postgres")},
			want: map[string][]string{"director": {"postgres"}},
		},
		{
			name: "drops Monit jobs",
			jobs: []models.Job{bpm("director", "nats", "legacy"), {Name: "nats", SchemaVersion: "2.0", Supervisor: "monit"}, {Name: "legacy"}},
			want: map[string][]string{},
		},
		{
			name: "drops jobs with no supervisor",
			jobs: []models.Job{bpm("director", "errand"), {Name: "errand", SchemaVersion: "2.0", Supervisor: "none"}},
			want: map[string][]string{},
		},
		{
			name: "ignores starts_after declared by jobs systemd does not supervise",
			jobs: []models.Job{bpm("director"), {Name: "nats", SchemaVersion: "2.0", Supervisor: "monit", StartsAfter: []string{"director"}}},
			want: map[string][]string{},
		},
		{
			name:      "rejects a cycle, naming its jobs",
			jobs:      []models.Job{bpm("a", "b"), bpm("b", "c"), bpm("c", "a"), bpm("d", "a")},
			wantError: "starts_after cycle: a -> b -> c -> a",
		},
		{
			name:      "rejects a job that starts after itself",
			jobs:      []models.Job{bpm("a", "a")},
			wantError: "starts_after cycle: a -> a",
		},
		{
			name: "a cycle only through a dropped job is not an error",
			jobs: []models.Job{bpm("a", "nats"), {Name: "nats", SchemaVersion: "2.0", Supervisor: "monit", StartsAfter: []string{"a"}}, bpm("b", "errand"), {Name: "errand", SchemaVersion: "2.0", Supervisor: "none", StartsAfter: []string{"b"}}},
			want: map[string][]string{},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, _, err := ResolveStartsAfter(test.jobs)
			if test.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("error = %v, want %q", err, test.wantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(test.want) {
				t.Fatalf("got %v, want %v", got, test.want)
			}
			for job, dependencies := range test.want {
				if strings.Join(got[job], ",") != strings.Join(dependencies, ",") {
					t.Fatalf("got %v, want %v", got, test.want)
				}
			}
		})
	}
}

func TestResolveStartsAfterReportsPresentJobsNotSupervisedByBPM(t *testing.T) {
	bpm := func(name string, startsAfter ...string) models.Job {
		return models.Job{Name: name, SchemaVersion: "2.0", Supervisor: "bpm", StartsAfter: startsAfter}
	}
	jobs := []models.Job{
		bpm("web", "db", "legacy", "absent", "cache", "none-job"),
		bpm("cache"),
		{Name: "db", SchemaVersion: "2.0", Supervisor: "monit"},
		{Name: "legacy"},
		{Name: "none-job", SchemaVersion: "2.0", Supervisor: "none"},
		{Name: "monit-job", SchemaVersion: "2.0", Supervisor: "monit", StartsAfter: []string{"cache", "db"}},
	}

	got, ignored, err := ResolveStartsAfter(jobs)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got["web"], ",") != "cache" {
		t.Fatalf("resolved = %v", got)
	}
	want := []IgnoredStartsAfter{{Job: "web", Dependency: "db"}, {Job: "web", Dependency: "legacy"}, {Job: "web", Dependency: "none-job"}}
	if len(ignored) != len(want) {
		t.Fatalf("ignored = %v, want %v", ignored, want)
	}
	for i := range want {
		if ignored[i] != want[i] {
			t.Fatalf("ignored = %v, want %v", ignored, want)
		}
	}
}
