//go:build !windows

package jobsupervisor

import (
	"strings"
	"time"

	"code.cloudfoundry.org/clock"

	bosherr "github.com/cloudfoundry/bosh-utils/errors"
	boshlog "github.com/cloudfoundry/bosh-utils/logger"

	boshhandler "github.com/cloudfoundry/bosh-agent/v2/handler"
	boshmonit "github.com/cloudfoundry/bosh-agent/v2/jobsupervisor/monit"
	boshplatform "github.com/cloudfoundry/bosh-agent/v2/platform"
	boshdir "github.com/cloudfoundry/bosh-agent/v2/settings/directories"
)

const jobSupervisorListenPort = 2825

type Provider struct {
	supervisors map[string]JobSupervisor
}

func NewProvider(
	platform boshplatform.Platform,
	client boshmonit.Client,
	logger boshlog.Logger,
	dirProvider boshdir.Provider,
	handler boshhandler.Handler,
) Provider {
	timeService := clock.NewClock()
	fs := platform.GetFs()
	runner := platform.GetRunner()
	monitJobSupervisor := NewMonitJobSupervisor(
		fs,
		runner,
		client,
		logger,
		dirProvider,
		jobSupervisorListenPort,
		MonitReloadOptions{
			MaxTries:               3,
			MaxCheckTries:          10,
			DelayBetweenCheckTries: 1 * time.Second,
		},
		timeService,
		platform.GetServiceManager(),
	)

	jobSupervisor := JobSupervisor(NewWrapperJobSupervisor(monitJobSupervisor, fs, dirProvider, logger))
	if supportsSystemdJobs(fs) {
		systemdSupervisor := NewSystemdJobSupervisor(fs, runner, logger, dirProvider)
		compositeSupervisor := NewCompositeJobSupervisor(monitJobSupervisor, systemdSupervisor, logger)
		jobSupervisor = NewWrapperJobSupervisor(compositeSupervisor, fs, dirProvider, logger)
	}

	return Provider{
		supervisors: map[string]JobSupervisor{
			"monit":      jobSupervisor,
			"dummy":      NewDummyJobSupervisor(),
			"dummy-nats": NewDummyNatsJobSupervisor(handler),
		},
	}
}

func supportsSystemdJobs(fs interface{ ReadFileString(string) (string, error) }) bool {
	contents, err := fs.ReadFileString("/etc/os-release")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(contents, "\n") {
		key, value, found := strings.Cut(line, "=")
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '\'' || value[0] == '"') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		if found && strings.TrimSpace(key) == "VERSION_CODENAME" && value == "resolute" {
			return true
		}
	}
	return false
}

func (p Provider) Get(name string) (supervisor JobSupervisor, err error) {
	supervisor, found := p.supervisors[name]
	if !found {
		err = bosherr.Errorf("JobSupervisor %s could not be found", name)
	}
	return
}
