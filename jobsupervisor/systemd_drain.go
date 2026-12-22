package jobsupervisor

import (
	"errors"
	"path/filepath"

	bosherr "github.com/cloudfoundry/bosh-utils/errors"
	boshsys "github.com/cloudfoundry/bosh-utils/system"
)

type systemdDrainRunner interface {
	RunCommand(string, ...string) (string, string, int, error)
}

// UnmonitorSystemdUnits disables automatic restarts for the selected units
// while a job drain script runs.
func UnmonitorSystemdUnits(fs boshsys.FileSystem, runner systemdDrainRunner, units []string) error {
	for _, unit := range units {
		dropIn := filepath.Join("/run/systemd/system", unit+".d", "agent-drain.conf")
		if err := fs.MkdirAll(filepath.Dir(dropIn), 0755); err != nil {
			return bosherr.WrapErrorf(err, "Creating drain drop-in for %s", unit)
		}
		if err := fs.WriteFileString(dropIn, "[Service]\nRestart=no\n"); err != nil {
			return bosherr.WrapErrorf(err, "Writing drain drop-in for %s", unit)
		}
	}
	if len(units) > 0 {
		if _, _, _, err := runner.RunCommand("systemctl", "daemon-reload"); err != nil {
			return bosherr.WrapError(err, "Reloading systemd after unmonitor")
		}
	}
	return nil
}

// ClearSystemdDrainDropIns removes drain overrides and reloads systemd.
func ClearSystemdDrainDropIns(fs boshsys.FileSystem, runner systemdDrainRunner, units []string) error {
	var errs []error
	for _, unit := range units {
		dropIn := filepath.Join("/run/systemd/system", unit+".d", "agent-drain.conf")
		if err := fs.RemoveAll(dropIn); err != nil {
			errs = append(errs, bosherr.WrapErrorf(err, "Removing drain drop-in for %s", unit))
		}
	}
	if len(units) > 0 {
		if _, _, _, err := runner.RunCommand("systemctl", "daemon-reload"); err != nil {
			errs = append(errs, bosherr.WrapError(err, "Reloading systemd after drain"))
		}
	}
	return errors.Join(errs...)
}
