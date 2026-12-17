package main

import (
	"fmt"
	"os"
	"time"

	boshlog "github.com/cloudfoundry/bosh-utils/logger"
	boshsys "github.com/cloudfoundry/bosh-utils/system"

	boshapp "github.com/cloudfoundry/bosh-agent/v2/app"
	"github.com/cloudfoundry/bosh-agent/v2/jobctl"
	boshdirs "github.com/cloudfoundry/bosh-agent/v2/settings/directories"
)

func runJobCtl(args []string) int {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		if _, err := fmt.Fprintln(os.Stdout, jobctl.Help); err != nil {
			return 1
		}
		return 0
	}
	logger := boshlog.NewWriterLogger(boshlog.LevelError, os.Stderr)
	controller := jobctl.New(
		boshsys.NewOsFileSystem(logger),
		boshsys.NewExecCmdRunner(logger),
		boshdirs.NewProvider(boshapp.DefaultBaseDirectory),
		500*time.Millisecond,
		5*time.Minute,
	)
	if err := controller.Run(args); err != nil {
		fmt.Fprintf(os.Stderr, "bosh-job-ctl: %s\n", err)
		return 1
	}
	return 0
}
