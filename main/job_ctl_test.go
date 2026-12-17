package main

import (
	"io"
	"os"
	"strings"
	"testing"
)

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
