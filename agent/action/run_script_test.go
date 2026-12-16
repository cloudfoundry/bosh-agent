package action_test

import (
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	boshlog "github.com/cloudfoundry/bosh-utils/logger"

	"github.com/cloudfoundry/bosh-agent/v2/agent/action"
	"github.com/cloudfoundry/bosh-agent/v2/agent/applier/applyspec"
	fakeapplyspec "github.com/cloudfoundry/bosh-agent/v2/agent/applier/applyspec/fakes"
	"github.com/cloudfoundry/bosh-agent/v2/agent/applier/models"
	boshscript "github.com/cloudfoundry/bosh-agent/v2/agent/script"
	"github.com/cloudfoundry/bosh-agent/v2/agent/script/scriptfakes"
)

var _ = Describe("RunScript", func() {
	var (
		fakeJobScriptProvider *scriptfakes.FakeJobScriptProvider
		specService           *fakeapplyspec.FakeV1Service
		runScriptAction       action.RunScriptAction
		options               action.RunScriptOptions
	)

	BeforeEach(func() {
		fakeJobScriptProvider = &scriptfakes.FakeJobScriptProvider{}
		specService = fakeapplyspec.NewFakeV1Service()
		specService.Spec.RenderedTemplatesArchiveSpec = &applyspec.RenderedTemplatesArchiveSpec{}
		logger := boshlog.NewLogger(boshlog.LevelNone)
		runScriptAction = action.NewRunScript(fakeJobScriptProvider, specService, logger)
		options = action.RunScriptOptions{
			Env: map[string]string{
				"FOO": "foo",
			},
		}
	})

	AssertActionIsAsynchronous(runScriptAction)
	AssertActionIsNotPersistent(runScriptAction)
	AssertActionIsLoggable(runScriptAction)

	AssertActionIsNotResumable(runScriptAction)
	AssertActionIsNotCancelable(runScriptAction)

	Describe("Run", func() {
		act := func() (map[string]string, error) { return runScriptAction.Run("run-me", options) }

		Context("when current spec can be retrieved", func() {
			var parallelScript *scriptfakes.FakeCancellableScript

			BeforeEach(func() {
				parallelScript = &scriptfakes.FakeCancellableScript{}
				fakeJobScriptProvider.NewParallelScriptReturns(parallelScript)
			})

			createFakeJob := func(jobName string) {
				spec := applyspec.JobTemplateSpec{Name: jobName}
				specService.Spec.JobSpec.JobTemplateSpecs = append(specService.Spec.JobSpec.JobTemplateSpecs, spec)
			}

			It("runs specified job scripts in parallel", func() {
				createFakeJob("fake-job-1")
				script1 := &scriptfakes.FakeScript{}
				script1.TagReturns("fake-job-1")

				createFakeJob("fake-job-2")
				script2 := &scriptfakes.FakeScript{}
				script2.TagReturns("fake-job-2")

				fakeJobScriptProvider.NewScriptStub = func(jobName, scriptName string, scriptEnv map[string]string) boshscript.Script {
					Expect(scriptName).To(Equal("run-me"))
					Expect(scriptEnv["FOO"]).To(Equal("foo"))

					if jobName == "fake-job-1" { //nolint:staticcheck
						return script1
					} else if jobName == "fake-job-2" {
						return script2
					} else {
						panic("Non-matching script created")
					}
				}

				parallelScript.RunReturns(nil)

				results, err := act()
				Expect(err).ToNot(HaveOccurred())
				Expect(results).To(Equal(map[string]string{}))

				Expect(parallelScript.RunCallCount()).To(Equal(1))

				scriptName, scripts := fakeJobScriptProvider.NewParallelScriptArgsForCall(0)
				Expect(scriptName).To(Equal("run-me"))
				Expect(scripts).To(Equal([]boshscript.Script{script1, script2}))
			})

			It("returns an error when parallel script fails", func() {
				parallelScript.RunReturns(errors.New("fake-error"))

				results, err := act()
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("fake-error"))
				Expect(results).To(Equal(map[string]string{}))
			})
		})

		Context("when current spec cannot be retrieved", func() {
			It("without current spec", func() {
				specService.GetErr = errors.New("fake-spec-get-error")

				results, err := act()
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("fake-spec-get-error"))
				Expect(results).To(Equal(map[string]string{}))
			})
		})
	})
})

var _ = Describe("RunJobScripts", func() {
	It("runs the named script for exactly the given jobs in parallel, as the run_script action does", func() {
		provider := &scriptfakes.FakeJobScriptProvider{}
		parallelScript := &scriptfakes.FakeCancellableScript{}
		parallelScript.RunReturns(errors.New("fake-pre-start-failed"))
		provider.NewParallelScriptReturns(parallelScript)
		provider.NewScriptStub = func(jobName, scriptName string, _ map[string]string) boshscript.Script {
			script := &scriptfakes.FakeScript{}
			script.TagReturns(jobName + "/" + scriptName)
			return script
		}

		err := action.RunJobScripts(provider, []models.Job{{Name: "api"}, {Name: "worker"}}, "pre-start", nil)
		Expect(err).To(MatchError("fake-pre-start-failed"))

		Expect(provider.NewScriptCallCount()).To(Equal(2))
		name, scripts := provider.NewParallelScriptArgsForCall(0)
		Expect(name).To(Equal("pre-start"))
		Expect(scripts).To(HaveLen(2))
		Expect(scripts[0].Tag()).To(Equal("api/pre-start"))
		Expect(scripts[1].Tag()).To(Equal("worker/pre-start"))
	})
})
