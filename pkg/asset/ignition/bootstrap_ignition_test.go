package ignition

import (
	"path/filepath"

	"github.com/go-openapi/swag/conv"
	. "github.com/onsi/ginkgo/v2/dsl/core"
	. "github.com/onsi/ginkgo/v2/dsl/table"
	. "github.com/onsi/gomega"
)

var _ = Describe("BootstrapIgnition manifests path", func() {
	DescribeTable("manifestsPathFor",
		func(enableInteractiveFlow *bool, ocpVersion string, expected string) {
			Expect(manifestsPathFor(enableInteractiveFlow, ocpVersion)).To(Equal(expected))
		},
		Entry("interactive flow with OCP >= 5.1", conv.Pointer(true), "5.1.0", systemManifestsPath),
		Entry("interactive flow with OCP < 5.1", conv.Pointer(true), "5.0.0", extraManifestsPath),
		Entry("interactive flow with OCP 4.x", conv.Pointer(true), "4.18.0", extraManifestsPath),
		Entry("non-interactive flow with new OCP", conv.Pointer(false), "5.1.0", extraManifestsPath),
		Entry("unset with new OCP", nil, "5.1.0", extraManifestsPath),
	)

	DescribeTable("supportsSystemManifests",
		func(ocpVersion string, expected bool) {
			Expect(supportsSystemManifests(ocpVersion)).To(Equal(expected))
		},
		Entry("OCP 5.1.0", "5.1.0", true),
		Entry("OCP 5.2.0", "5.2.0", true),
		Entry("OCP 5.1.1", "5.1.1", true),
		Entry("OCP 5.0.0", "5.0.0", false),
		Entry("OCP 4.18.0", "4.18.0", false),
		Entry("OCP with pre-release suffix below 5.1", "5.0.0-ec.3", false),
		Entry("OCP 5.1 with pre-release suffix", "5.1.0-ec.1", true),
		Entry("empty version", "", false),
		Entry("invalid version", "invalid", false),
	)

	DescribeTable("writes generated manifests under manifestsPath",
		func(dir string, write func(i *BootstrapIgnition) error, fileName string) {
			i := &BootstrapIgnition{manifestsPath: dir}
			Expect(write(i)).To(Succeed())
			Expect(hasStorageFile(i.Config, filepath.Join(dir, fileName))).To(BeTrue())
		},
		Entry("OperatorHub in system-manifests", systemManifestsPath,
			func(i *BootstrapIgnition) error { return i.disableDefaultCatalogSources() }, "operatorhub-cluster.yaml"),
		Entry("OperatorHub in extra-manifests", extraManifestsPath,
			func(i *BootstrapIgnition) error { return i.disableDefaultCatalogSources() }, "operatorhub-cluster.yaml"),
		Entry("core password MachineConfig in system-manifests", systemManifestsPath,
			func(i *BootstrapIgnition) error { return i.setCoreUserPass("master", "hash") }, "99-master-set-core-pass.yaml"),
		Entry("core password MachineConfig in extra-manifests", extraManifestsPath,
			func(i *BootstrapIgnition) error { return i.setCoreUserPass("master", "hash") }, "99-master-set-core-pass.yaml"),
	)

	It("keeps post-installation CRs under extra-manifests", func() {
		Expect(filepath.Join(extraManifestsPath, postInstallationCrsDir)).To(Equal("/etc/assisted/extra-manifests/post-installation"))
	})
})
