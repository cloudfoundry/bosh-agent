package jobsupervisor

import (
	"fmt"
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
// reboot (Q6): every schema_version >= 2 job, whatever its supervisor.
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
