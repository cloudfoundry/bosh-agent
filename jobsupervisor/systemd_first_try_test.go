package jobsupervisor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestClassifySystemdFirstTry(t *testing.T) {
	cases := []struct {
		name  string
		state firstTryUnit
		want  firstTryOutcome
	}{
		{"ready quickly", firstTryUnit{active: "active", sub: "running"}, firstTryActive},
		{"first attempt running", firstTryUnit{active: "activating", sub: "start"}, firstTryPending},
		{"queued behind After=", firstTryUnit{active: "inactive", sub: "dead", job: "42"}, firstTryPending},
		{"timed out, waiting to retry", firstTryUnit{active: "activating", sub: "auto-restart"}, firstTryFailed},
		{"timed out, retry queued", firstTryUnit{active: "activating", sub: "auto-restart-queued"}, firstTryFailed},
		{"timing out (SIGTERM sent)", firstTryUnit{active: "deactivating", sub: "stop-sigterm", job: "42"}, firstTryFailed},
		{"retry running", firstTryUnit{active: "activating", sub: "start", restarts: 1}, firstTryFailed},
		{"recovered on retry", firstTryUnit{active: "active", sub: "running", restarts: 1}, firstTryFailed},
		{"start limit hit", firstTryUnit{active: "failed", sub: "failed", restarts: 3}, firstTryFailed},
		{"never queued", firstTryUnit{active: "inactive", sub: "dead"}, firstTryFailed},
	}
	for _, c := range cases {
		if got := classifySystemdFirstTry(c.state); got != c.want {
			t.Errorf("%s: got %d want %d", c.name, got, c.want)
		}
	}
}

// snapshotRunner answers `show` from a list of snapshots (the last one repeats).
type snapshotRunner struct {
	snapshots [][]firstTryUnit
	shows     int
	calls     []string
}

func (r *snapshotRunner) RunCommand(name string, args ...string) (string, string, int, error) {
	r.calls = append(r.calls, strings.Join(append([]string{name}, args...), " "))
	switch args[0] {
	case "reset-failed":
		return "", "Unit a.service not loaded.", 1, errors.New("exit status 1")
	case "show":
		i := r.shows
		if i >= len(r.snapshots) {
			i = len(r.snapshots) - 1
		}
		r.shows++
		var out strings.Builder
		for _, s := range r.snapshots[i] {
			fmt.Fprintf(&out, "Id=%s\nActiveState=%s\nSubState=%s\nNRestarts=%d\nJob=%s\n\n", s.name, s.active, s.sub, s.restarts, s.job)
		}
		return out.String(), "", 0, nil
	}
	return "", "", 0, nil
}

func TestStartAndWaitSystemdFirstTryPassesWhenEveryUnitBecomesActive(t *testing.T) {
	r := &snapshotRunner{snapshots: [][]firstTryUnit{
		{{name: "a", active: "activating", sub: "start"}, {name: "b", active: "inactive", sub: "dead", job: "7"}},
		{{name: "a", active: "active", sub: "running"}, {name: "b", active: "activating", sub: "start"}},
		{{name: "a", active: "active", sub: "running"}, {name: "b", active: "active", sub: "running"}},
	}}
	if err := StartSystemdFirstTry(r, []string{"a", "b"}, []string{"t.target"}); err != nil {
		t.Fatalf("reset-failed errors must be ignored: %v", err)
	}
	if err := WaitSystemdFirstTry(context.Background(), r, []string{"a", "b"}, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if r.shows != 3 || r.calls[0] != "systemctl reset-failed a b" || r.calls[1] != "systemctl start --no-block t.target" {
		t.Fatalf("shows=%d calls=%v", r.shows, r.calls)
	}
}

func TestWaitSystemdFirstTryFailsOnAnyFailedFirstAttempt(t *testing.T) {
	r := &snapshotRunner{snapshots: [][]firstTryUnit{
		{{name: "a", active: "activating", sub: "start"}, {name: "b", active: "activating", sub: "start"}},
		{{name: "a", active: "active", sub: "running", restarts: 1}, {name: "b", active: "active", sub: "running"}},
	}}
	err := WaitSystemdFirstTry(context.Background(), r, []string{"a", "b"}, time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "a") || strings.Contains(err.Error(), "b") {
		t.Fatalf("want failure naming only a, got %v", err)
	}
}

func TestWaitSystemdFirstTryStopsWhenCancelled(t *testing.T) {
	r := &snapshotRunner{snapshots: [][]firstTryUnit{{{name: "a", active: "activating", sub: "start"}}}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := WaitSystemdFirstTry(ctx, r, []string{"a"}, time.Millisecond); !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
}

func TestWaitSystemdFirstTryRejectsMissingUnits(t *testing.T) {
	r := &snapshotRunner{snapshots: [][]firstTryUnit{{{name: "a", active: "active", sub: "running"}}}}
	if err := WaitSystemdFirstTry(context.Background(), r, []string{"a", "b"}, time.Millisecond); err == nil {
		t.Fatal("a unit missing from systemctl show must not pass")
	}
}
