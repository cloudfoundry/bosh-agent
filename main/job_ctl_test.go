package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudfoundry/bosh-agent/v2/app"
)

func TestJobCtlBaseDirectoryUsesInstalledLinkAndDefaults(t *testing.T) {
	root := t.TempDir()
	installedLink := filepath.Join(root, "bosh-vm", "bosh", "bin", "bosh-job-ctl")
	if got, want := jobCtlBaseDirectory(installedLink), filepath.Join(root, "bosh-vm"); got != want {
		t.Fatalf("installed base directory = %q, want %q", got, want)
	}
	if got := jobCtlBaseDirectory("bosh-agent"); got != app.DefaultBaseDirectory {
		t.Fatalf("default base directory = %q, want %q", got, app.DefaultBaseDirectory)
	}
}

func TestJobCtlHelpExplainsDrainOptions(t *testing.T) {
	oldStdout := os.Stdout
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = writer
	exitCode := runJobCtl([]string{"--help"})
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	os.Stdout = oldStdout
	output, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if exitCode != 0 || !strings.Contains(string(output), "--skip-drain") || !strings.Contains(string(output), "never runs the job-level drain") {
		t.Fatalf("help output = %q, exit code = %d", output, exitCode)
	}
}

func TestJobCtlHelpReturnsFailureWhenOutputCannotBeWritten(t *testing.T) {
	oldStdout := os.Stdout
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	os.Stdout = writer
	defer func() { os.Stdout = oldStdout }()
	if exitCode := runJobCtl([]string{"--help"}); exitCode != 1 {
		t.Fatalf("exit code = %d, want 1 for failed output", exitCode)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
}
