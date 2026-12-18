package ignition

import (
	"testing"

	"github.com/coreos/ignition/v2/config/v3_2/types"
	. "github.com/onsi/ginkgo/v2/dsl/core"
	. "github.com/onsi/ginkgo/v2/dsl/table"
	. "github.com/onsi/gomega"
	"github.com/openshift/appliance/pkg/releasebundle"
	"github.com/vincent-petithory/dataurl"
	"sigs.k8s.io/yaml"
)

func hasStorageFile(cfg types.Config, path string) bool {
	for _, f := range cfg.Storage.Files {
		if f.Path == path {
			return true
		}
	}
	return false
}

var _ = Describe("Test InteractiveFlow Ignition", func() {
	var (
		ign *types.Config
	)

	BeforeEach(func() {
		ign = &types.Config{
			Storage: types.Storage{},
		}
	})

	It("Default additional files with system-manifests", func() {
		i := *NewInteractiveFlowIgnition("4.20.5", systemManifestsPath)
		i.AppendToIgnition(ign)
		Expect(ign.Storage.Files).To(HaveLen(3))

		for _, f := range []string{
			"/etc/assisted/interactive-ui",
			"/etc/assisted/no-config-image",
			"/etc/assisted/system-manifests/internalreleaseimage.yaml",
		} {
			data, err := ignitionGetFileData(ign, f)
			Expect(err).NotTo(HaveOccurred())
			Expect(data).NotTo(BeNil())
		}
	})

	It("Default additional files with extra-manifests", func() {
		i := *NewInteractiveFlowIgnition("4.20.5", extraManifestsPath)
		i.AppendToIgnition(ign)
		Expect(ign.Storage.Files).To(HaveLen(3))

		for _, f := range []string{
			"/etc/assisted/interactive-ui",
			"/etc/assisted/no-config-image",
			"/etc/assisted/extra-manifests/internalreleaseimage.yaml",
		} {
			data, err := ignitionGetFileData(ign, f)
			Expect(err).NotTo(HaveOccurred())
			Expect(data).NotTo(BeNil())
		}
	})

	DescribeTable("Release names",
		func(bundleVersion string, expectedReleaseStr string) {
			i := *NewInteractiveFlowIgnition(bundleVersion, systemManifestsPath)
			i.AppendToIgnition(ign)

			data, err := ignitionGetFileData(ign, "/etc/assisted/system-manifests/internalreleaseimage.yaml")
			Expect(err).NotTo(HaveOccurred())
			Expect(data).NotTo(BeNil())

			type IRI struct {
				Spec struct {
					Releases []struct {
						Name string `yaml:"name"`
					} `yaml:"releases"`
				} `yaml:"spec"`
			}
			var iri IRI
			err = yaml.Unmarshal(data, &iri)
			Expect(err).NotTo(HaveOccurred())
			Expect(iri.Spec.Releases[0].Name).To(Equal(expectedReleaseStr))

			// The bundle pushed to the registry by the data ISO is named with the
			// same helper and the same version. Both names must be identical,
			// otherwise the MCO cannot match the manifest to the pushed bundle.
			Expect(iri.Spec.Releases[0].Name).To(Equal(releasebundle.Tag(bundleVersion)))
		},
		Entry("EC release, arch-qualified", "4.21.0-ec.3-x86_64", "ocp-release-bundle-4.21.0-ec.3-x86_64"),
		Entry("GA release, arch-qualified", "4.20.5-x86_64", "ocp-release-bundle-4.20.5-x86_64"),
		Entry("EC release on s390x", "4.21.0-ec.2-s390x", "ocp-release-bundle-4.21.0-ec.2-s390x"),
		Entry("nightly release, already suffixed", "4.14.0-0.nightly-2025-11-23-025204", "ocp-release-bundle-4.14.0-0.nightly-2025-11-23-025204"),
		Entry("CI release, already suffixed", "4.15.0-0.ci-2025-11-22-162639", "ocp-release-bundle-4.15.0-0.ci-2025-11-22-162639"),
		Entry("trim releases longer than 64 chars", "4.22.0-0.ci-2026-02-09-204741-test-ci-op-phx0mrh8-latest", "ocp-release-bundle-4.22.0-0.ci-2026-02-09-204741-test-ci-op-phx0"),
	)
})

// RecoveryIgnition behavior: interactive flow is appended to Bootstrap (not Unconfigured),
// so it appears in Bootstrap and Merged but not in Unconfigured.
var _ = Describe("RecoveryIgnition interactive flow placement", func() {
	DescribeTable("places interactive flow files in Bootstrap using the given manifests path",
		func(manifestsPath string) {
			interactiveFlowPaths := []string{
				"/etc/assisted/interactive-ui",
				"/etc/assisted/no-config-image",
				manifestsPath + "/internalreleaseimage.yaml",
			}

			unconfigured := types.Config{Storage: types.Storage{}}
			bootstrap := types.Config{Storage: types.Storage{}}
			NewInteractiveFlowIgnition("4.20.5", manifestsPath).AppendToIgnition(&bootstrap)

			for _, p := range interactiveFlowPaths {
				Expect(hasStorageFile(unconfigured, p)).To(BeFalse(), "interactive flow file %q should not be in Unconfigured", p)
				Expect(hasStorageFile(bootstrap, p)).To(BeTrue(), "interactive flow file %q should be in Bootstrap", p)
			}
		},
		Entry("system-manifests", systemManifestsPath),
		Entry("extra-manifests", extraManifestsPath),
	)

	It("leaves Bootstrap without interactive flow when nothing is appended", func() {
		bootstrap := types.Config{Storage: types.Storage{}}
		Expect(hasStorageFile(bootstrap, "/etc/assisted/interactive-ui")).To(BeFalse())
	})
})

func ignitionGetFileData(ign *types.Config, filePath string) ([]byte, error) {
	for _, f := range ign.Storage.Files {
		if f.Path == filePath {
			if f.Contents.Source != nil {
				contents, err := dataurl.DecodeString(*f.Contents.Source)
				if err != nil {
					return nil, err
				}
				return contents.Data, err
			}
		}
	}
	return nil, nil
}

func TestIgnition(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "ignition_test")
}
