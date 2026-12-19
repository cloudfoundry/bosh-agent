package jobsupervisor_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	boshlog "github.com/cloudfoundry/bosh-utils/logger"
	fakesys "github.com/cloudfoundry/bosh-utils/system/fakes"

	boshalert "github.com/cloudfoundry/bosh-agent/v2/agent/alert"
	"github.com/cloudfoundry/bosh-agent/v2/jobsupervisor"
	"github.com/cloudfoundry/bosh-agent/v2/jobsupervisor/fakes"
	boshdir "github.com/cloudfoundry/bosh-agent/v2/settings/directories"
)

type rebootStarter interface {
	StartRebootHooks(func(string) error) <-chan struct{}
}

// bpmDelegate is a fake supervisor with systemd jobs: it records the reboot
// sequence's steps in order.
type bpmDelegate struct {
	*fakes.FakeJobSupervisor
	mu      sync.Mutex
	steps   *[]string
	waitErr error
}

func (d *bpmDelegate) record(step string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	*d.steps = append(*d.steps, step)
}

func (d *bpmDelegate) StartBPMJobs() error { d.record("start"); return nil }

func (d *bpmDelegate) WaitBPMJobsFirstTry(ctx context.Context) error {
	d.record("wait")
	if d.waitErr != nil {
		return d.waitErr
	}
	return ctx.Err()
}

type rebootFixture struct {
	fs       *fakesys.FakeFileSystem
	dirs     boshdir.Provider
	delegate *bpmDelegate
	wrapper  jobsupervisor.JobSupervisor
	steps    []string
}

func newRebootFixture() *rebootFixture {
	f := &rebootFixture{fs: fakesys.NewFakeFileSystem(), dirs: boshdir.NewProvider("/var/vcap")}
	f.delegate = &bpmDelegate{FakeJobSupervisor: fakes.NewFakeJobSupervisor(), steps: &f.steps}
	f.delegate.StatusStatus = "running"
	f.wrapper = jobsupervisor.NewWrapperJobSupervisor(f.delegate, f.fs, f.dirs, boshlog.NewLogger(boshlog.LevelNone))
	return f
}

func (f *rebootFixture) scripts(failing string) func(string) error {
	return func(name string) error {
		f.delegate.record(name)
		if name == failing {
			return errors.New(name + " failed")
		}
		return nil
	}
}

func (f *rebootFixture) run(t *testing.T, runScript func(string) error) {
	t.Helper()
	<-f.wrapper.(rebootStarter).StartRebootHooks(runScript)
}

func TestRebootHooksRunPreStartThenStartAndWaitThenPostStart(t *testing.T) {
	f := newRebootFixture()
	f.run(t, f.scripts(""))
	if got := len(f.steps); got != 4 || f.steps[0] != "pre-start" || f.steps[1] != "start" || f.steps[2] != "wait" || f.steps[3] != "post-start" {
		t.Fatalf("steps = %v", f.steps)
	}
	if got := f.wrapper.Status(); got != "running" {
		t.Fatalf("status after a clean reboot sequence = %q", got)
	}
}

func TestRebootHooksStopAtTheFirstFailureAndReportFailing(t *testing.T) {
	for failing, want := range map[string][]string{
		"pre-start":  {"pre-start"},
		"wait":       {"pre-start", "start", "wait"},
		"post-start": {"pre-start", "start", "wait", "post-start"},
	} {
		t.Run(failing, func(t *testing.T) {
			f := newRebootFixture()
			if failing == "wait" {
				f.delegate.waitErr = errors.New("unit failed its first try")
			}
			f.run(t, f.scripts(failing))
			if len(f.steps) != len(want) {
				t.Fatalf("steps = %v, want %v", f.steps, want)
			}
			if got := f.wrapper.Status(); got != "failing" {
				t.Fatalf("status after failed %s = %q, want failing", failing, got)
			}
			if err := f.wrapper.Start(); err != nil {
				t.Fatal(err)
			}
			if got := f.wrapper.Status(); got != "running" {
				t.Fatalf("Director start did not clear the reboot failure: %q", got)
			}
		})
	}
}

func TestRebootHooksWithoutSystemdJobsRunOnlyTheHooks(t *testing.T) {
	f := newRebootFixture()
	wrapper := jobsupervisor.NewWrapperJobSupervisor(f.delegate.FakeJobSupervisor, f.fs, f.dirs, boshlog.NewLogger(boshlog.LevelNone))
	<-wrapper.(rebootStarter).StartRebootHooks(f.scripts(""))
	if len(f.steps) != 2 || f.steps[0] != "pre-start" || f.steps[1] != "post-start" {
		t.Fatalf("steps = %v", f.steps)
	}
}

func TestDirectorActionsCancelTheRebootSequence(t *testing.T) {
	actions := map[string]func(jobsupervisor.JobSupervisor) error{
		"start":         jobsupervisor.JobSupervisor.Start,
		"stop":          jobsupervisor.JobSupervisor.Stop,
		"stop-and-wait": jobsupervisor.JobSupervisor.StopAndWait,
		"unmonitor":     jobsupervisor.JobSupervisor.Unmonitor,
		"reload":        jobsupervisor.JobSupervisor.Reload,
		"remove-jobs":   jobsupervisor.JobSupervisor.RemoveAllJobs,
	}
	for name, action := range actions {
		t.Run(name, func(t *testing.T) {
			f := newRebootFixture()
			inPreStart, release := make(chan struct{}), make(chan struct{})
			done := f.wrapper.(rebootStarter).StartRebootHooks(func(script string) error {
				f.delegate.record(script)
				if script == "pre-start" {
					close(inPreStart)
					<-release
				}
				return nil
			})
			<-inPreStart
			if got := f.wrapper.Status(); got != "starting" {
				t.Fatalf("status during the reboot sequence = %q, want starting", got)
			}
			if err := action(f.wrapper); err != nil {
				t.Fatal(err)
			}
			close(release)
			<-done
			if len(f.steps) != 1 {
				t.Fatalf("sequence continued after Director %s: %v", name, f.steps)
			}
			if got := f.wrapper.Status(); got != "running" {
				t.Fatalf("a cancelled sequence must not report failing, got %q", got)
			}
		})
	}
}

func TestDetectRebootComparesThePersistedKernelBootID(t *testing.T) {
	fs := fakesys.NewFakeFileSystem()
	dirs := boshdir.NewProvider("/var/vcap")
	const bootIDPath = "/proc/sys/kernel/random/boot_id"
	persisted := "/var/vcap/data/bosh-agent/boot-id"

	if rebooted, err := jobsupervisor.DetectReboot(fs, dirs, bootIDPath); err != nil || rebooted {
		t.Fatalf("without a kernel boot ID (e.g. Windows): rebooted=%v err=%v", rebooted, err)
	}
	if fs.FileExists(persisted) {
		t.Fatal("recorded a boot ID that could not be read")
	}

	if err := fs.WriteFileString(bootIDPath, "aaaa\n"); err != nil {
		t.Fatal(err)
	}
	if rebooted, err := jobsupervisor.DetectReboot(fs, dirs, bootIDPath); err != nil || rebooted {
		t.Fatalf("first boot without a persisted ID must not count as a reboot: %v %v", rebooted, err)
	}
	if got, _ := fs.ReadFileString(persisted); got != "aaaa" { //nolint:errcheck
		t.Fatalf("persisted boot ID = %q", got)
	}
	if rebooted, err := jobsupervisor.DetectReboot(fs, dirs, bootIDPath); err != nil || rebooted {
		t.Fatalf("agent restart (same boot ID) counted as a reboot: %v %v", rebooted, err)
	}

	if err := fs.WriteFileString(bootIDPath, "bbbb\n"); err != nil {
		t.Fatal(err)
	}
	if rebooted, err := jobsupervisor.DetectReboot(fs, dirs, bootIDPath); err != nil || !rebooted {
		t.Fatalf("new boot ID was not detected as a reboot: %v %v", rebooted, err)
	}
	if rebooted, err := jobsupervisor.DetectReboot(fs, dirs, bootIDPath); err != nil || rebooted {
		t.Fatalf("agent restart after a reboot reran the reboot sequence: %v %v", rebooted, err)
	}
}

type suppressibleMonitor struct {
	*fakes.FakeJobSupervisor
	planned chan func() bool
}

func (m *suppressibleMonitor) MonitorJobFailuresUnless(_ jobsupervisor.JobFailureHandler, planned func() bool) error {
	m.planned <- planned
	return nil
}

// The reboot sequence is a planned start: the wrapper has systemd's failure
// monitor hold alerts while it runs.
func TestWrapperSuppressesSystemdFailureAlertsDuringTheRebootSequence(t *testing.T) {
	delegate := &suppressibleMonitor{FakeJobSupervisor: fakes.NewFakeJobSupervisor(), planned: make(chan func() bool, 1)}
	wrapper := jobsupervisor.NewWrapperJobSupervisor(delegate, fakesys.NewFakeFileSystem(), boshdir.NewProvider("/var/vcap"), boshlog.NewLogger(boshlog.LevelNone))
	if err := wrapper.MonitorJobFailures(func(boshalert.MonitAlert) error { return nil }); err != nil {
		t.Fatal(err)
	}
	var planned func() bool
	select {
	case planned = <-delegate.planned:
	default:
		t.Fatal("wrapper did not pass a planned-change predicate to the failure monitor")
	}
	if planned() {
		t.Fatal("no reboot sequence, yet alerts are suppressed")
	}
	release := make(chan struct{})
	done := wrapper.(interface {
		StartRebootHooks(func(string) error) <-chan struct{}
	}).StartRebootHooks(func(string) error {
		<-release
		return nil
	})
	if !planned() {
		t.Fatal("alerts must be suppressed while the reboot sequence runs")
	}
	close(release)
	<-done
	if planned() {
		t.Fatal("alerts still suppressed after the reboot sequence")
	}
}

func TestWrapperSuppressesFailurePollAfterRebootSequenceFinishesBetweenPolls(t *testing.T) {
	delegate := &suppressibleMonitor{FakeJobSupervisor: fakes.NewFakeJobSupervisor(), planned: make(chan func() bool, 1)}
	wrapper := jobsupervisor.NewWrapperJobSupervisor(delegate, fakesys.NewFakeFileSystem(), boshdir.NewProvider("/var/vcap"), boshlog.NewLogger(boshlog.LevelNone))
	if err := wrapper.MonitorJobFailures(func(boshalert.MonitAlert) error { return nil }); err != nil {
		t.Fatal(err)
	}
	planned := <-delegate.planned
	done := wrapper.(rebootStarter).StartRebootHooks(func(string) error { return nil })
	<-done
	if !planned() {
		t.Fatal("the first poll after a completed reboot sequence was not suppressed")
	}
	if planned() {
		t.Fatal("the completed reboot sequence suppressed more than one poll")
	}
}
