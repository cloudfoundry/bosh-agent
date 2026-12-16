package jobsupervisor

import "testing"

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
