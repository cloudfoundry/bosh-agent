package jobsupervisor

import (
	"fmt"
	"strconv"
	"strings"
)

func ResolveJobSupervisor(schemaVersion, configured string) (string, error) {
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
		return "", fmt.Errorf("invalid schema_version %q: expected MAJOR.MINOR", schemaVersion)
	}
	major, majorErr := strconv.Atoi(parts[0])
	minor, minorErr := strconv.Atoi(parts[1])
	if majorErr != nil || minorErr != nil || major < 0 || minor < 0 {
		return "", fmt.Errorf("invalid schema_version %q: expected MAJOR.MINOR", schemaVersion)
	}
	if major > 2 || (major == 2 && minor > 0) {
		return "", fmt.Errorf("unsupported schema_version %q; this agent supports up to 2.0", schemaVersion)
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
