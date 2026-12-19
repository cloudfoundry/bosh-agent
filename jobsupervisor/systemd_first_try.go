package jobsupervisor

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	bosherr "github.com/cloudfoundry/bosh-utils/errors"
)

type systemctl interface {
	RunCommand(string, ...string) (string, string, int, error)
}

type firstTryOutcome int

const (
	firstTryPending firstTryOutcome = iota
	firstTryActive
	firstTryFailed
)

type firstTryUnit struct {
	name, active, sub, job string
	restarts               int
}

// classifySystemdFirstTry decides whether a unit's first start attempt is
// still running, succeeded, or failed (start timeout, exit before ready, or a
// crash after ready). It relies on NRestarts being 0 when the start was
// issued, which StartSystemdFirstTry ensures with reset-failed.
func classifySystemdFirstTry(unit firstTryUnit) firstTryOutcome {
	switch {
	case unit.active == "inactive" && unit.job != "":
		return firstTryPending
	case unit.active == "activating" && !strings.HasPrefix(unit.sub, "auto-restart") && unit.restarts == 0:
		return firstTryPending
	case unit.active == "active" && unit.restarts == 0:
		return firstTryActive
	default:
		return firstTryFailed
	}
}

// StartSystemdFirstTry zeroes the units' restart counters and starts startNames
// without waiting. reset-failed exits non-zero for units systemd has not loaded
// yet, which have nothing to reset, so its error is ignored.
func StartSystemdFirstTry(runner systemctl, units, startNames []string) error {
	runner.RunCommand("systemctl", append([]string{"reset-failed"}, units...)...) //nolint:errcheck
	args := append([]string{"start", "--no-block"}, startNames...)
	if _, _, _, err := runner.RunCommand("systemctl", args...); err != nil {
		return bosherr.WrapErrorf(err, "Starting %s", strings.Join(startNames, " "))
	}
	return nil
}

// WaitSystemdFirstTry polls until every unit is active on its first attempt or
// has failed it. The wait is bounded by the units' own start timeouts; ctx is
// for cancellation.
func WaitSystemdFirstTry(ctx context.Context, runner systemctl, units []string, poll time.Duration) error {
	for {
		states, err := showFirstTryUnits(runner, units)
		if err != nil {
			return err
		}
		pending := false
		var failed []string
		for _, unit := range units {
			switch classifySystemdFirstTry(states[unit]) {
			case firstTryPending:
				pending = true
			case firstTryFailed:
				failed = append(failed, unit)
			}
		}
		if !pending {
			if len(failed) > 0 {
				return bosherr.Errorf("Units failed their first start attempt: %s", strings.Join(failed, ", "))
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for units to start: %w", ctx.Err())
		case <-time.After(poll):
		}
	}
}

func showFirstTryUnits(runner systemctl, units []string) (map[string]firstTryUnit, error) {
	args := append([]string{"show", "-p", "Id", "-p", "ActiveState", "-p", "SubState", "-p", "Job", "-p", "NRestarts"}, units...)
	stdout, _, _, err := runner.RunCommand("systemctl", args...)
	if err != nil {
		return nil, bosherr.WrapError(err, "Querying systemd unit states")
	}
	result := make(map[string]firstTryUnit, len(units))
	var current firstTryUnit
	flush := func() {
		if current.name != "" {
			result[current.name] = current
		}
		current = firstTryUnit{}
	}
	for _, line := range strings.Split(stdout, "\n") {
		key, value, _ := strings.Cut(line, "=")
		switch key {
		case "Id":
			flush()
			current.name = value
		case "ActiveState":
			current.active = value
		case "SubState":
			current.sub = value
		case "Job":
			current.job = value
		case "NRestarts":
			current.restarts, _ = strconv.Atoi(value) //nolint:errcheck
		}
	}
	flush()
	for _, unit := range units {
		if _, found := result[unit]; !found {
			return nil, bosherr.Errorf("systemd did not return state for unit %s", unit)
		}
	}
	return result, nil
}
