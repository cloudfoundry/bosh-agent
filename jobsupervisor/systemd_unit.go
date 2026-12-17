//go:build !windows

package jobsupervisor

import (
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"
)

type bpmProcess struct {
	Name           string   `yaml:"name"`
	ReadyTimeout   string   `yaml:"ready_timeout"`
	RestartsOnExit []string `yaml:"restarts_on_exit"`
}

type bpmConfig struct {
	Processes []bpmProcess `yaml:"processes"`
}

func systemdUnitName(jobName, processName string) string {
	return "bosh-job-" + escapeSystemdUnitComponent(jobName) + "." + escapeSystemdUnitComponent(processName) + ".service"
}

func escapeSystemdUnitComponent(value string) string {
	var escaped strings.Builder
	for i := 0; i < len(value); i++ {
		b := value[i]
		if b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_' || b == '-' {
			escaped.WriteByte(b)
		} else {
			escaped.WriteString(`\x`)
			escaped.WriteString(hex.EncodeToString([]byte{b}))
		}
	}
	return escaped.String()
}

func escapeSystemdArgument(value string) (string, error) {
	if strings.ContainsAny(value, "\x00\n\r") {
		return "", fmt.Errorf("systemd command argument contains a forbidden control character")
	}
	value = strings.ReplaceAll(value, "%", "%%")
	value = strings.ReplaceAll(value, "\\", "\\\\")
	value = strings.ReplaceAll(value, `"`, `\"`)
	return `"` + value + `"`, nil
}

func generateSystemdUnit(jobName string, process bpmProcess, bpmPath string, afterUnits []string, processesByName map[string]bpmProcess) (string, error) {
	if process.Name == "" {
		return "", fmt.Errorf("process name cannot be empty")
	}
	if bpmPath == "" {
		bpmPath = "/usr/bin/bpm"
	}
	jobArg, err := escapeSystemdArgument(jobName)
	if err != nil {
		return "", err
	}
	processArg, err := escapeSystemdArgument(process.Name)
	if err != nil {
		return "", err
	}
	bpmArg, err := escapeSystemdArgument(bpmPath)
	if err != nil {
		return "", err
	}
	timeout := "5m"
	if process.ReadyTimeout != "" {
		timeout = process.ReadyTimeout
		if _, err := time.ParseDuration(timeout); err != nil {
			return "", fmt.Errorf("process %q has invalid ready_timeout %q", process.Name, timeout)
		}
	}
	unitName := systemdUnitName(jobName, process.Name)
	restartSec := "10s"
	if len(process.RestartsOnExit) > 0 {
		// The checker's own startup grace bounds how often its targets can restart.
		restartSec = "1s"
	}
	var after, partOf strings.Builder
	sort.Strings(afterUnits)
	for _, dependency := range afterUnits {
		after.WriteString("After=")
		after.WriteString(dependency)
		after.WriteByte('\n')
	}
	checkers := make([]string, 0, len(processesByName))
	for checker := range processesByName {
		checkers = append(checkers, checker)
	}
	sort.Strings(checkers)
	for _, checkerName := range checkers {
		checker := processesByName[checkerName]
		for _, target := range checker.RestartsOnExit {
			if target == process.Name {
				partOf.WriteString("PartOf=")
				partOf.WriteString(systemdUnitName(jobName, checker.Name))
				partOf.WriteByte('\n')
			}
		}
	}
	return fmt.Sprintf(`[Unit]
Description=BOSH job %s process %s (%s)
PartOf=bosh-jobs.target
StartLimitIntervalSec=0
%s%s
[Service]
Type=notify
NotifyAccess=main
TimeoutStartSec=%s
KillMode=mixed
ExecStartPre=-%s stop %s -p %s
ExecStart=%s run --systemd %s -p %s
ExecStopPost=%s stop %s -p %s
TimeoutStopSec=20s
Restart=always
RestartSec=%s
`, jobName, process.Name, unitName, after.String(), partOf.String(), timeout, bpmArg, jobArg, processArg, bpmArg, jobArg, processArg, bpmArg, jobArg, processArg, restartSec), nil
}
