package applier_test

import (
	"errors"
	"fmt"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/cloudfoundry/bosh-utils/logger/loggerfakes"
	boshuuid "github.com/cloudfoundry/bosh-utils/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/cloudfoundry/bosh-agent/v2/agent/applier"
	fakeas "github.com/cloudfoundry/bosh-agent/v2/agent/applier/applyspec/fakes"
	fakejobs "github.com/cloudfoundry/bosh-agent/v2/agent/applier/jobs/jobsfakes"
	"github.com/cloudfoundry/bosh-agent/v2/agent/applier/models"
	fakepackages "github.com/cloudfoundry/bosh-agent/v2/agent/applier/packages/fakes"
	fakejobsuper "github.com/cloudfoundry/bosh-agent/v2/jobsupervisor/fakes"
	boshsettings "github.com/cloudfoundry/bosh-agent/v2/settings"
	boshdirs "github.com/cloudfoundry/bosh-agent/v2/settings/directories"
	fakesettings "github.com/cloudfoundry/bosh-agent/v2/settings/fakes"
)

type FakeLogRotateDelegate struct {
	SetupLogrotateErr  error
	SetupLogrotateArgs SetupLogrotateArgs
}

type SetupLogrotateArgs struct {
	GroupName string
	BasePath  string
	Size      string
}

func (d *FakeLogRotateDelegate) SetupLogrotate(groupName, basePath, size string) error {
	d.SetupLogrotateArgs = SetupLogrotateArgs{groupName, basePath, size}
	return d.SetupLogrotateErr
}

// systemdCapableSupervisor is a supervisor that can run supervisor: bpm jobs
// under systemd, as on a supported platform.
type systemdCapableSupervisor struct {
	*fakejobsuper.FakeJobSupervisor
}

func (systemdCapableSupervisor) ConfigureBPMJob(string, int, string, []string) error { return nil }

// unitWritingSupervisor records the RecoverBPMJobs calls a systemd-capable supervisor receives.
type unitWritingSupervisor struct {
	systemdCapableSupervisor
	recovered  [][]models.Job
	deferStart []bool
	err        error
}

func (s *unitWritingSupervisor) RecoverBPMJobs(jobs []models.Job, deferStart bool) error {
	s.recovered = append(s.recovered, jobs)
	s.deferStart = append(s.deferStart, deferStart)
	return s.err
}

func buildJob() models.Job {
	uuidGen := boshuuid.NewGenerator()
	uuid, err := uuidGen.Generate()
	Expect(err).ToNot(HaveOccurred())
	return models.Job{Name: "fake-job-name" + uuid, Version: "fake-version-name"}
}

func buildPackage() models.Package {
	uuidGen := boshuuid.NewGenerator()
	uuid, err := uuidGen.Generate()
	Expect(err).ToNot(HaveOccurred())
	return models.Package{Name: "fake-package-name" + uuid, Version: "fake-package-name"}
}

var _ = Describe("concreteApplier", func() {
	var (
		jobApplier        *fakejobs.FakeApplier
		packageApplier    *fakepackages.FakeApplier
		logRotateDelegate *FakeLogRotateDelegate
		jobSupervisor     *fakejobsuper.FakeJobSupervisor
		agentApplier      applier.Applier
		settingsService   boshsettings.Service
		logger            *loggerfakes.FakeLogger
	)

	BeforeEach(func() {
		logger = &loggerfakes.FakeLogger{}
		jobApplier = &fakejobs.FakeApplier{}
		packageApplier = fakepackages.NewFakeApplier()
		logRotateDelegate = &FakeLogRotateDelegate{}
		jobSupervisor = fakejobsuper.NewFakeJobSupervisor()
		settingsService = &fakesettings.FakeSettingsService{}
		agentApplier = applier.NewConcreteApplier(
			jobApplier,
			packageApplier,
			logRotateDelegate,
			jobSupervisor,
			boshdirs.NewProvider("/fake-base-dir"),
			settingsService.GetSettings(),
			logger,
		)
	})

	Describe("Prepare", func() {
		It("prepares each jobs", func() {
			job := buildJob()

			err := agentApplier.Prepare(
				&fakeas.FakeApplySpec{JobResults: []models.Job{job}},
			)
			Expect(err).ToNot(HaveOccurred())
			Expect(jobApplier.PrepareCallCount()).To(Equal(1))
			Expect(jobApplier.PrepareArgsForCall(0)).To(Equal(job))
		})

		It("returns error when preparing jobs fails", func() {
			job := buildJob()

			jobApplier.PrepareReturns(errors.New("fake-prepare-job-error"))

			err := agentApplier.Prepare(
				&fakeas.FakeApplySpec{JobResults: []models.Job{job}},
			)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("fake-prepare-job-error"))
		})

		It("prepares each packages", func() {
			pkg1 := buildPackage()
			pkg2 := buildPackage()

			err := agentApplier.Prepare(
				&fakeas.FakeApplySpec{PackageResults: []models.Package{pkg1, pkg2}},
			)
			Expect(err).ToNot(HaveOccurred())
			Expect(packageApplier.PreparedPackages).To(ConsistOf(pkg1, pkg2))
		})

		It("returns error when preparing packages fails", func() {
			pkg := buildPackage()

			packageApplier.PrepareError = errors.New("fake-prepare-package-error")

			err := agentApplier.Prepare(
				&fakeas.FakeApplySpec{PackageResults: []models.Package{pkg}},
			)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("fake-prepare-package-error"))
		})

		It("deletes the job source from the blobstore after preparing", func() {
			job := buildJob()

			err := agentApplier.Prepare(&fakeas.FakeApplySpec{JobResults: []models.Job{job}})
			Expect(err).ToNot(HaveOccurred())

			Expect(jobApplier.DeleteSourceBlobsCallCount()).To(Equal(1))
			Expect(jobApplier.DeleteSourceBlobsArgsForCall(0)).To(Equal([]models.Job{job}))
		})

		It("returns an error when deleting the source blobs fails", func() {
			job := buildJob()
			jobApplier.DeleteSourceBlobsReturns(errors.New("boom"))

			err := agentApplier.Apply(&fakeas.FakeApplySpec{JobResults: []models.Job{job}})
			Expect(err).To(HaveOccurred())

			Expect(jobApplier.DeleteSourceBlobsCallCount()).To(Equal(1))
			Expect(jobApplier.DeleteSourceBlobsArgsForCall(0)).To(Equal([]models.Job{job}))
		})
	})

	Describe("Configure jobs", func() {
		It("reloads job supervisor", func() {
			job1 := models.Job{Name: "fake-job-name-1", Version: "fake-version-name-1"}
			job2 := models.Job{Name: "fake-job-name-2", Version: "fake-version-name-2"}
			jobs := []models.Job{job1, job2}

			err := agentApplier.ConfigureJobs(&fakeas.FakeApplySpec{JobResults: jobs})
			Expect(err).ToNot(HaveOccurred())

			Expect(jobSupervisor.Reloaded).To(BeTrue())
		})

		It("configures jobs in reverse order", func() {
			job1 := models.Job{Name: "fake-job-name-1", Version: "fake-version-name-1"}
			job2 := models.Job{Name: "fake-job-name-2", Version: "fake-version-name-2"}
			jobs := []models.Job{job1, job2}

			err := agentApplier.ConfigureJobs(&fakeas.FakeApplySpec{JobResults: jobs})
			Expect(err).ToNot(HaveOccurred())

			Expect(jobApplier.ConfigureCallCount()).To(Equal(2))
			job, _ := jobApplier.ConfigureArgsForCall(0)
			Expect(job).To(Equal(job2))
			job, _ = jobApplier.ConfigureArgsForCall(1)
			Expect(job).To(Equal(job1))
		})
	})

	Describe("Apply", func() {
		It("removes all jobs from job supervisor", func() {
			err := agentApplier.Apply(&fakeas.FakeApplySpec{})
			Expect(err).ToNot(HaveOccurred())

			Expect(jobSupervisor.RemovedAllJobs).To(BeTrue())
		})

		Context("when a starts_after cycle remains among systemd jobs", func() {
			cycle := []models.Job{
				{Name: "a", SchemaVersion: "2.0", Supervisor: "bpm", StartsAfter: []string{"b"}},
				{Name: "b", SchemaVersion: "2.0", Supervisor: "bpm", StartsAfter: []string{"a"}},
			}

			It("fails before removing or applying any job", func() {
				agentApplier = applier.NewConcreteApplier(jobApplier, packageApplier, logRotateDelegate,
					systemdCapableSupervisor{jobSupervisor}, boshdirs.NewProvider("/fake-base-dir"), settingsService.GetSettings(), logger)

				err := agentApplier.Apply(&fakeas.FakeApplySpec{JobResults: cycle})
				Expect(err).To(MatchError(ContainSubstring("starts_after cycle: a -> b -> a")))
				Expect(jobSupervisor.RemovedAllJobs).To(BeFalse())
				Expect(jobApplier.ApplyCallCount()).To(Equal(0))
			})

			It("ignores starts_after on platforms without systemd jobs, where every job uses Monit", func() {
				Expect(agentApplier.Apply(&fakeas.FakeApplySpec{JobResults: cycle})).To(Succeed())
			})
		})

		Context("when a bpm job starts_after a job supervised by Monit", func() {
			jobs := []models.Job{
				{Name: "web", SchemaVersion: "2.0", Supervisor: "bpm", StartsAfter: []string{"db", "absent"}},
				{Name: "db", SchemaVersion: "2.0", Supervisor: "monit"},
			}

			It("warns naming both jobs, and stays silent about absent jobs", func() {
				agentApplier = applier.NewConcreteApplier(jobApplier, packageApplier, logRotateDelegate,
					systemdCapableSupervisor{jobSupervisor}, boshdirs.NewProvider("/fake-base-dir"), settingsService.GetSettings(), logger)

				Expect(agentApplier.Apply(&fakeas.FakeApplySpec{JobResults: jobs})).To(Succeed())

				Expect(logger.WarnCallCount()).To(Equal(1))
				_, message, args := logger.WarnArgsForCall(0)
				Expect(fmt.Sprintf(message, args...)).To(Equal("job web starts_after db, but db is not supervised by bpm on this VM; the ordering is ignored"))
			})
		})

		Context("when the supervisor runs bpm jobs under systemd", func() {
			var supervisor *unitWritingSupervisor
			jobs := []models.Job{
				{Name: "web", SchemaVersion: "2.0", Supervisor: "bpm"},
				{Name: "legacy"},
			}

			BeforeEach(func() {
				supervisor = &unitWritingSupervisor{systemdCapableSupervisor: systemdCapableSupervisor{jobSupervisor}}
				agentApplier = applier.NewConcreteApplier(jobApplier, packageApplier, logRotateDelegate,
					supervisor, boshdirs.NewProvider("/fake-base-dir"), settingsService.GetSettings(), logger)
			})

			It("writes the units of the applied jobs without starting them, so a pre-start script can control its own job", func() {
				Expect(agentApplier.Apply(&fakeas.FakeApplySpec{JobResults: jobs})).To(Succeed())

				Expect(supervisor.recovered).To(Equal([][]models.Job{jobs}))
				Expect(supervisor.deferStart).To(Equal([]bool{true}))
			})

			It("fails the apply when the units cannot be written", func() {
				supervisor.err = errors.New("fake-unit-error")

				err := agentApplier.Apply(&fakeas.FakeApplySpec{JobResults: jobs})
				Expect(err).To(MatchError(ContainSubstring("fake-unit-error")))
			})
		})

		It("removes all previous jobs from job supervisor before starting to apply jobs", func() {
			// force remove all error
			jobSupervisor.RemovedAllJobsErr = errors.New("fake-remove-all-jobs-error")

			job := buildJob()
			agentApplier.Apply(&fakeas.FakeApplySpec{JobResults: []models.Job{job}}) //nolint:errcheck

			// check that jobs were not applied before removing other jobs
			Expect(jobApplier.ApplyCallCount()).To(Equal(0))
		})

		It("returns error if removing all jobs from job supervisor fails", func() {
			jobSupervisor.RemovedAllJobsErr = errors.New("fake-remove-all-jobs-error")

			err := agentApplier.Apply(&fakeas.FakeApplySpec{})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("fake-remove-all-jobs-error"))
		})

		It("apply applies jobs", func() {
			job := buildJob()

			err := agentApplier.Apply(&fakeas.FakeApplySpec{JobResults: []models.Job{job}})

			Expect(err).ToNot(HaveOccurred())
			Expect(jobApplier.ApplyCallCount()).To(Equal(1))
			Expect(jobApplier.ApplyArgsForCall(0)).To(Equal(job))
		})

		It("apply errs when applying jobs errs", func() {
			job := buildJob()

			jobApplier.ApplyReturns(errors.New("fake-apply-job-error"))

			err := agentApplier.Apply(&fakeas.FakeApplySpec{JobResults: []models.Job{job}})

			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("fake-apply-job-error"))
		})

		It("asked jobApplier to keep only the jobs in the desired specs", func() {
			desiredJob := buildJob()

			err := agentApplier.Apply(&fakeas.FakeApplySpec{JobResults: []models.Job{desiredJob}})

			Expect(err).ToNot(HaveOccurred())

			Expect(jobApplier.KeepOnlyCallCount()).To(Equal(1))
			Expect(jobApplier.KeepOnlyArgsForCall(0)).To(Equal([]models.Job{desiredJob}))
		})

		It("returns error when jobApplier fails to keep only the jobs in the desired specs", func() {
			jobApplier.KeepOnlyReturns(errors.New("fake-keep-only-error"))

			desiredJob := buildJob()

			err := agentApplier.Apply(&fakeas.FakeApplySpec{JobResults: []models.Job{desiredJob}})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("fake-keep-only-error"))
		})

		It("apply applies packages", func() {
			pkg1 := buildPackage()
			pkg2 := buildPackage()

			err := agentApplier.Apply(&fakeas.FakeApplySpec{PackageResults: []models.Package{pkg1, pkg2}})
			Expect(err).ToNot(HaveOccurred())
			Expect(packageApplier.AppliedPackages).To(Equal([]models.Package{pkg1, pkg2}))
		})

		It("apply errs when applying packages errs", func() {
			pkg := buildPackage()

			packageApplier.ApplyError = errors.New("fake-apply-package-error")

			err := agentApplier.Apply(&fakeas.FakeApplySpec{PackageResults: []models.Package{pkg}})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("fake-apply-package-error"))
		})

		It("asked packageApplier to keep only the packages in the desired specs", func() {
			desiredPkg := buildPackage()

			err := agentApplier.Apply(&fakeas.FakeApplySpec{PackageResults: []models.Package{desiredPkg}})
			Expect(err).ToNot(HaveOccurred())
			Expect(packageApplier.KeptOnlyPackages).To(Equal([]models.Package{desiredPkg}))
		})

		It("returns error when packageApplier fails to keep only the packages in the desired specs", func() {
			packageApplier.KeepOnlyErr = errors.New("fake-keep-only-error")

			desiredPkg := buildPackage()

			err := agentApplier.Apply(&fakeas.FakeApplySpec{PackageResults: []models.Package{desiredPkg}})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("fake-keep-only-error"))
		})

		It("apply does not configure jobs", func() {
			job1 := models.Job{Name: "fake-job-name-1", Version: "fake-version-name-1"}
			job2 := models.Job{Name: "fake-job-name-2", Version: "fake-version-name-2"}
			jobs := []models.Job{job1, job2}

			err := agentApplier.Apply(&fakeas.FakeApplySpec{JobResults: jobs})
			Expect(err).ToNot(HaveOccurred())

			Expect(jobApplier.ConfigureCallCount()).To(Equal(0))

			Expect(jobSupervisor.Reloaded).To(BeTrue())
		})

		It("apply errs if monitor fails reload", func() {
			var jobs []models.Job
			jobSupervisor.ReloadErr = errors.New("error reloading monit")

			err := agentApplier.Apply(&fakeas.FakeApplySpec{JobResults: jobs})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("error reloading monit"))
		})

		It("apply sets up logrotation", func() {
			err := agentApplier.Apply(&fakeas.FakeApplySpec{MaxLogFileSizeResult: "fake-size"})
			Expect(err).ToNot(HaveOccurred())

			assert.Equal(GinkgoT(), logRotateDelegate.SetupLogrotateArgs, SetupLogrotateArgs{
				GroupName: boshsettings.VCAPUsername,
				BasePath:  filepath.Clean("/fake-base-dir"),
				Size:      "fake-size",
			})
		})

		It("apply errs if setup logrotate fails", func() {
			logRotateDelegate.SetupLogrotateErr = errors.New("fake-set-up-logrotate-error")

			err := agentApplier.Apply(&fakeas.FakeApplySpec{})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("fake-set-up-logrotate-error"))
		})

		It("deletes the job source from the blobstore after applying", func() {
			job := buildJob()

			err := agentApplier.Apply(&fakeas.FakeApplySpec{JobResults: []models.Job{job}})
			Expect(err).ToNot(HaveOccurred())

			Expect(jobApplier.DeleteSourceBlobsCallCount()).To(Equal(1))
			Expect(jobApplier.DeleteSourceBlobsArgsForCall(0)).To(Equal([]models.Job{job}))
		})

		It("returns an error when deleting the source blobs fails", func() {
			job := buildJob()
			jobApplier.DeleteSourceBlobsReturns(errors.New("boom"))

			err := agentApplier.Apply(&fakeas.FakeApplySpec{JobResults: []models.Job{job}})
			Expect(err).To(HaveOccurred())

			Expect(jobApplier.DeleteSourceBlobsCallCount()).To(Equal(1))
			Expect(jobApplier.DeleteSourceBlobsArgsForCall(0)).To(Equal([]models.Job{job}))
		})
	})
})
