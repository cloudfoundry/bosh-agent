package jobsupervisor

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"

	bosherr "github.com/cloudfoundry/bosh-utils/errors"
	boshsys "github.com/cloudfoundry/bosh-utils/system"

	boshdir "github.com/cloudfoundry/bosh-agent/v2/settings/directories"
)

// LocalStop records a `bosh-job-ctl stop <job>`. Processes holds the names the
// job's processes have in Processes(), so the agent can report them as stopped
// without knowing which supervisor runs them.
type LocalStop struct {
	Job       string   `json:"job"`
	Processes []string `json:"processes"`
}

// LocalStopsDir is on the tmpfs the agent mounts at bootstrap
// (/var/vcap/data/sys/run), so local stops survive an agent restart and are
// cleared by a reboot.
func LocalStopsDir(dirProvider boshdir.Provider) string {
	return filepath.Join(dirProvider.DataDir(), "sys", "run", "bosh-agent", "local-stops")
}

func localStopPath(dirProvider boshdir.Provider, job string) string {
	return filepath.Join(LocalStopsDir(dirProvider), job+".json")
}

func WriteLocalStop(fs boshsys.FileSystem, dirProvider boshdir.Provider, stop LocalStop) error {
	contents, err := json.Marshal(stop)
	if err != nil {
		return bosherr.WrapError(err, "Serializing local job stop")
	}
	if err := fs.MkdirAll(LocalStopsDir(dirProvider), 0750); err != nil {
		return bosherr.WrapError(err, "Creating local job stop directory")
	}
	path := localStopPath(dirProvider, stop.Job)
	if err := fs.WriteFile(path+".tmp", contents); err != nil {
		return bosherr.WrapErrorf(err, "Recording local stop of job %s", stop.Job)
	}
	if err := fs.Rename(path+".tmp", path); err != nil {
		return bosherr.WrapErrorf(err, "Recording local stop of job %s", stop.Job)
	}
	return nil
}

func RemoveLocalStop(fs boshsys.FileSystem, dirProvider boshdir.Provider, job string) error {
	if err := fs.RemoveAll(localStopPath(dirProvider, job)); err != nil {
		return bosherr.WrapErrorf(err, "Clearing local stop of job %s", job)
	}
	return nil
}

func ClearLocalStops(fs boshsys.FileSystem, dirProvider boshdir.Provider) error {
	if err := fs.RemoveAll(LocalStopsDir(dirProvider)); err != nil {
		return bosherr.WrapError(err, "Clearing local job stops")
	}
	return nil
}

func ReadLocalStops(fs boshsys.FileSystem, dirProvider boshdir.Provider) ([]LocalStop, error) {
	dir := LocalStopsDir(dirProvider)
	if !fs.FileExists(dir) {
		return nil, nil
	}
	var paths []string
	err := fs.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() && strings.HasSuffix(path, ".json") {
			paths = append(paths, path)
		}
		return nil
	})
	if err != nil {
		return nil, bosherr.WrapError(err, "Listing local job stops")
	}
	sort.Strings(paths)
	stops := make([]LocalStop, 0, len(paths))
	for _, path := range paths {
		contents, err := fs.ReadFile(path)
		if err != nil {
			return nil, bosherr.WrapErrorf(err, "Reading local job stop %s", path)
		}
		var stop LocalStop
		if err := json.Unmarshal(contents, &stop); err != nil {
			return nil, bosherr.WrapErrorf(err, "Parsing local job stop %s", path)
		}
		stops = append(stops, stop)
	}
	return stops, nil
}

// SystemdUnitIdentity is the job and process a generated unit runs, as
// persisted in the systemd unit inventory.
type SystemdUnitIdentity struct {
	Job     string `json:"job"`
	Process string `json:"process"`
}

// SystemdInventoryPath is the persisted map of generated unit name to identity.
func SystemdInventoryPath(dirProvider boshdir.Provider) string {
	return filepath.Join(dirProvider.DataDir(), "bosh-agent", "systemd-units.json")
}

// SystemdStopIntentPath is the systemd supervisor's persisted Director stop intent.
func SystemdStopIntentPath(dirProvider boshdir.Provider) string {
	return filepath.Join(dirProvider.DataDir(), "bosh-agent", "systemd-stopped")
}

// DirectorStopped reports whether the Director's last lifecycle action was a
// stop, for either supervisor.
func DirectorStopped(fs boshsys.FileSystem, dirProvider boshdir.Provider) bool {
	return fs.FileExists(filepath.Join(dirProvider.MonitDir(), "stopped")) || fs.FileExists(SystemdStopIntentPath(dirProvider))
}
