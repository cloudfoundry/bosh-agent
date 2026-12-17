//go:build !windows

package jobsupervisor_test

import (
	"testing"

	boshlog "github.com/cloudfoundry/bosh-utils/logger"
	fakesys "github.com/cloudfoundry/bosh-utils/system/fakes"

	"github.com/cloudfoundry/bosh-agent/v2/jobsupervisor"
	"github.com/cloudfoundry/bosh-agent/v2/jobsupervisor/fakes"
	boshdir "github.com/cloudfoundry/bosh-agent/v2/settings/directories"
)

func TestLocalStopsLiveInTheAgentTmpfsRunDirectory(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	dirs := boshdir.NewProvider("/var/vcap")
	if got := jobsupervisor.LocalStopsDir(dirs); got != "/var/vcap/data/sys/run/bosh-agent/local-stops" {
		t.Fatalf("local stops dir = %q", got)
	}
	if err := jobsupervisor.WriteLocalStop(fs, dirs, jobsupervisor.LocalStop{Job: "api", Processes: []string{"api/web"}}); err != nil {
		t.Fatal(err)
	}
	if err := jobsupervisor.WriteLocalStop(fs, dirs, jobsupervisor.LocalStop{Job: "db", Processes: []string{"postgres"}}); err != nil {
		t.Fatal(err)
	}
	stops, err := jobsupervisor.ReadLocalStops(fs, dirs)
	if err != nil || len(stops) != 2 || stops[0].Job != "api" || stops[0].Processes[0] != "api/web" || stops[1].Job != "db" {
		t.Fatalf("ReadLocalStops() = %#v, %v", stops, err)
	}
	if err := jobsupervisor.RemoveLocalStop(fs, dirs, "api"); err != nil {
		t.Fatal(err)
	}
	stops, err = jobsupervisor.ReadLocalStops(fs, dirs)
	if err != nil || len(stops) != 1 || stops[0].Job != "db" {
		t.Fatalf("after RemoveLocalStop: %#v, %v", stops, err)
	}
	if err := jobsupervisor.ClearLocalStops(fs, dirs); err != nil {
		t.Fatal(err)
	}
	if stops, err = jobsupervisor.ReadLocalStops(fs, dirs); err != nil || len(stops) != 0 {
		t.Fatalf("after ClearLocalStops: %#v, %v", stops, err)
	}
}

func TestDirectorStopIntentCoversMonitAndSystemdMarkers(t *testing.T) {
	dirs := boshdir.NewProvider("/var/vcap")
	for _, marker := range []string{"/var/vcap/monit/stopped", "/var/vcap/data/bosh-agent/systemd-stopped"} {
		fs := fakesys.NewFakeFileSystem()
		if jobsupervisor.DirectorStopped(fs, dirs) {
			t.Fatal("no marker must not read as Director-stopped")
		}
		if err := fs.WriteFileString(marker, ""); err != nil {
			t.Fatal(err)
		}
		if !jobsupervisor.DirectorStopped(fs, dirs) {
			t.Fatalf("%s was not treated as Director stop intent", marker)
		}
	}
}

func newLocalStopWrapper(t *testing.T) (*fakesys.FakeFileSystem, boshdir.Provider, *fakes.FakeJobSupervisor, jobsupervisor.JobSupervisor) {
	t.Helper()
	fs := fakesys.NewFakeFileSystem()
	dirs := boshdir.NewProvider("/var/vcap")
	delegate := fakes.NewFakeJobSupervisor()
	return fs, dirs, delegate, jobsupervisor.NewWrapperJobSupervisor(delegate, fs, dirs, boshlog.NewLogger(boshlog.LevelNone))
}

func TestWrapperReportsLocallyStoppedProcessesAsStopped(t *testing.T) {
	fs, dirs, delegate, wrapper := newLocalStopWrapper(t)
	delegate.StatusStatus = "failing"
	delegate.ProcessesStatus = []jobsupervisor.Process{
		{Name: "api/web", State: "failing"},
		{Name: "postgres", State: "unknown"},
		{Name: "worker/run", State: "running"},
	}
	if err := jobsupervisor.WriteLocalStop(fs, dirs, jobsupervisor.LocalStop{Job: "api", Processes: []string{"api/web"}}); err != nil {
		t.Fatal(err)
	}
	if err := jobsupervisor.WriteLocalStop(fs, dirs, jobsupervisor.LocalStop{Job: "db", Processes: []string{"postgres"}}); err != nil {
		t.Fatal(err)
	}
	processes, err := wrapper.Processes()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"api/web": "stopped", "postgres": "stopped", "worker/run": "running"}
	for _, process := range processes {
		if want[process.Name] != process.State {
			t.Fatalf("process %s state = %q, want %q", process.Name, process.State, want[process.Name])
		}
	}
	if got := wrapper.Status(); got != "stopped" {
		t.Fatalf("instance with locally stopped jobs and healthy siblings = %q, want stopped", got)
	}

	delegate.StatusStatus = "running"
	delegate.ProcessesStatus = []jobsupervisor.Process{{Name: "api/web", State: "running"}, {Name: "worker/run", State: "running"}}
	if processes, err := wrapper.Processes(); err != nil || processes[0].State != "running" {
		t.Fatalf("a locally stopped process that is running must report running, got %q", processes[0].State)
	}
	if got := wrapper.Status(); got != "running" {
		t.Fatalf("local stop whose processes run again = %q, want running", got)
	}
	delegate.ProcessesStatus = []jobsupervisor.Process{{Name: "api/web", State: "failing"}, {Name: "worker/run", State: "starting"}}
	if got := wrapper.Status(); got != "starting" {
		t.Fatalf("starting sibling must not be hidden by a local stop, got %q", got)
	}
	delegate.ProcessesStatus[1].State = "failing"
	if got := wrapper.Status(); got != "failing" {
		t.Fatalf("failing sibling must not be hidden by a local stop, got %q", got)
	}
}

func TestWrapperIgnoresLocalStopsThatMatchNoProcessOrADirectorStop(t *testing.T) {
	fs, dirs, delegate, wrapper := newLocalStopWrapper(t)
	delegate.StatusStatus = "running"
	delegate.ProcessesStatus = []jobsupervisor.Process{{Name: "worker/run", State: "running"}}
	if err := jobsupervisor.WriteLocalStop(fs, dirs, jobsupervisor.LocalStop{Job: "gone", Processes: []string{"gone/web"}}); err != nil {
		t.Fatal(err)
	}
	if got := wrapper.Status(); got != "running" {
		t.Fatalf("stale local stop changed status to %q", got)
	}
	delegate.StatusStatus = "stopped"
	delegate.ProcessesStatus = []jobsupervisor.Process{{Name: "gone/web", State: "unknown"}}
	if err := fs.WriteFileString("/var/vcap/monit/stopped", ""); err != nil {
		t.Fatal(err)
	}
	if got := wrapper.Status(); got != "stopped" {
		t.Fatalf("Director stop must take precedence over local stops, got %q", got)
	}
}

func TestWrapperDirectorStartAndStopClearLocalStops(t *testing.T) {
	for name, action := range map[string]func(jobsupervisor.JobSupervisor) error{
		"start":         jobsupervisor.JobSupervisor.Start,
		"stop":          jobsupervisor.JobSupervisor.Stop,
		"stop-and-wait": jobsupervisor.JobSupervisor.StopAndWait,
	} {
		t.Run(name, func(t *testing.T) {
			fs, dirs, _, wrapper := newLocalStopWrapper(t)
			if err := jobsupervisor.WriteLocalStop(fs, dirs, jobsupervisor.LocalStop{Job: "api", Processes: []string{"api/web"}}); err != nil {
				t.Fatal(err)
			}
			if err := action(wrapper); err != nil {
				t.Fatal(err)
			}
			if stops, err := jobsupervisor.ReadLocalStops(fs, dirs); err != nil || len(stops) != 0 {
				t.Fatalf("Director %s left local stops: %#v, %v", name, stops, err)
			}
		})
	}
}
