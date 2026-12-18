package ignition

import (
	"fmt"
	"path/filepath"

	igntypes "github.com/coreos/ignition/v2/config/v3_2/types"
	"github.com/openshift/appliance/pkg/releasebundle"
	"github.com/openshift/installer/pkg/asset/ignition"
)

// interactiveFlowIgnition takes care of generating the additional
// ignition files required to support the interactive flow.
type interactiveFlowIgnition struct {
	// bundleVersion is the release version used to name the release bundle, as
	// returned by release.BundleVersion. The same value names the bundle pushed
	// to the registry in the data ISO.
	bundleVersion string
	// manifestsPath is where manifests are written (system-manifests or extra-manifests).
	manifestsPath string
}

// NewInteractiveFlowIgnition creates an interactiveFlowIgnition that writes
// IRI manifests to manifestsPath.
func NewInteractiveFlowIgnition(bundleVersion, manifestsPath string) *interactiveFlowIgnition {
	return &interactiveFlowIgnition{
		bundleVersion: bundleVersion,
		manifestsPath: manifestsPath,
	}
}

func (i *interactiveFlowIgnition) AppendToIgnition(ign *igntypes.Config) {
	i.appendControlFiles(ign)
	i.appendInternalReleaseImageManifest(ign)
}

func (i *interactiveFlowIgnition) appendControlFiles(ign *igntypes.Config) {
	interactiveUIFile := ignition.FileFromString("/etc/assisted/interactive-ui", "root", 0644, "")
	ign.Storage.Files = append(ign.Storage.Files, interactiveUIFile)

	// Explicitly disable the load-config-iso service, not required in the OVE flow
	// (even though disabled by default, the udev rule may require it).
	noConfigImageFile := ignition.FileFromString("/etc/assisted/no-config-image", "root", 0644, "")
	ign.Storage.Files = append(ign.Storage.Files, noConfigImageFile)
}

func (i *interactiveFlowIgnition) appendInternalReleaseImageManifest(ign *igntypes.Config) {
	ocpBundleStr := releasebundle.Tag(i.bundleVersion)

	iriContent := fmt.Sprintf(`apiVersion: machineconfiguration.openshift.io/v1
kind: InternalReleaseImage
metadata:
  name: cluster
spec:
  releases:
  - name: %s
`, ocpBundleStr)

	iriFile := ignition.FileFromString(filepath.Join(i.manifestsPath, "internalreleaseimage.yaml"), "root", 0644, iriContent)
	ign.Storage.Files = append(ign.Storage.Files, iriFile)
}
