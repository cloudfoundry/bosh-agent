package jobsupervisor

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/cloudfoundry/bosh-agent/v2/agent/applier/models"
)

func ResolveJobSupervisor(schemaVersion, configured string) (string, error) {
	major, err := schemaMajorVersion(schemaVersion)
	if err != nil {
		return "", err
	}
	if configured == "" {
		if major >= 2 {
			return "bpm", nil
		}
		return "monit", nil
	}
	switch configured {
	case "monit", "bpm", "none":
		return configured, nil
	default:
		return "", fmt.Errorf("unknown supervisor %q", configured)
	}
}

// RebootHookJobs returns the jobs whose pre-start and post-start rerun on a
// reboot: every schema_version >= 2 job, whatever its supervisor.
func RebootHookJobs(jobs []models.Job) ([]models.Job, error) {
	var result []models.Job
	for _, job := range jobs {
		major, err := schemaMajorVersion(job.SchemaVersion)
		if err != nil {
			return nil, err
		}
		if major >= 2 {
			result = append(result, job)
		}
	}
	return result, nil
}

// IgnoredStartsAfter is a starts_after entry of a bpm job naming a job that is
// present on the instance but not supervised by bpm, so the ordering is dropped.
type IgnoredStartsAfter struct {
	Job        string
	Dependency string
}

// ResolveStartsAfter resolves the starts_after the Director and CLI pass as
// declared for a VM whose supervisor: bpm jobs run under systemd. On
// legacy platforms every job falls back to Monit and starts_after is unused.
// It returns, for each systemd job with dependencies left, the systemd jobs
// it starts after, and the dependencies dropped because the named job is
// present but supervised by Monit or by nothing. Jobs absent from the
// instance are dropped silently.
func ResolveStartsAfter(jobs []models.Job) (map[string][]string, []IgnoredStartsAfter, error) {
	declared := make(map[string][]string)
	present := make(map[string]bool)
	for _, job := range jobs {
		present[job.Name] = true
		supervisor, err := ResolveJobSupervisor(job.SchemaVersion, job.Supervisor)
		if err != nil {
			return nil, nil, err
		}
		if supervisor == "bpm" {
			declared[job.Name] = job.StartsAfter
		}
	}
	var ignored []IgnoredStartsAfter
	for _, job := range jobs {
		dependencies, isBPM := declared[job.Name]
		if !isBPM {
			continue
		}
		for _, dependency := range dependencies {
			if _, bpm := declared[dependency]; !bpm && present[dependency] {
				ignored = append(ignored, IgnoredStartsAfter{Job: job.Name, Dependency: dependency})
			}
		}
	}
	resolved, err := resolveStartsAfter(declared)
	if err != nil {
		return nil, nil, err
	}
	return resolved, ignored, nil
}

// resolveStartsAfter applies the starts_after rules to declared, keyed by the jobs
// systemd supervises on this VM: it drops dependencies that are not keys
// (jobs absent from the instance, or supervised by Monit or by nothing) and
// rejects a cycle among the rest with an error naming the jobs in it.
func resolveStartsAfter(declared map[string][]string) (map[string][]string, error) {
	resolved := make(map[string][]string)
	for job, dependencies := range declared {
		for _, dependency := range dependencies {
			if _, found := declared[dependency]; found {
				resolved[job] = append(resolved[job], dependency)
			}
		}
	}
	names := make([]string, 0, len(declared))
	for job := range declared {
		names = append(names, job)
	}
	sort.Strings(names)
	visited := make(map[string]bool)
	var path []string
	var visit func(string) error
	visit = func(job string) error {
		for i, onPath := range path {
			if onPath == job {
				return fmt.Errorf("starts_after cycle: %s", strings.Join(append(path[i:], job), " -> "))
			}
		}
		if visited[job] {
			return nil
		}
		path = append(path, job)
		for _, dependency := range resolved[job] {
			if err := visit(dependency); err != nil {
				return err
			}
		}
		path = path[:len(path)-1]
		visited[job] = true
		return nil
	}
	for _, job := range names {
		if err := visit(job); err != nil {
			return nil, err
		}
	}
	return resolved, nil
}

func schemaMajorVersion(schemaVersion string) (int, error) {
	if schemaVersion == "" {
		schemaVersion = "1.0"
	}
	if !strings.Contains(schemaVersion, ".") {
		if _, err := strconv.Atoi(schemaVersion); err == nil {
			schemaVersion += ".0"
		}
	}
	parts := strings.Split(schemaVersion, ".")
	if len(parts) != 2 {
		return 0, fmt.Errorf("invalid schema_version %q: expected MAJOR.MINOR", schemaVersion)
	}
	major, majorErr := strconv.Atoi(parts[0])
	minor, minorErr := strconv.Atoi(parts[1])
	if majorErr != nil || minorErr != nil || major < 0 || minor < 0 {
		return 0, fmt.Errorf("invalid schema_version %q: expected MAJOR.MINOR", schemaVersion)
	}
	if major > 2 || (major == 2 && minor > 0) {
		return 0, fmt.Errorf("unsupported schema_version %q; this agent supports up to 2.0", schemaVersion)
	}
	return major, nil
}
