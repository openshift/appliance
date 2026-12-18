package release

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/coreos/stream-metadata-go/arch"
	"github.com/go-openapi/swag/conv"
	"github.com/openconfig/goyang/pkg/indent"
	"github.com/openshift/appliance/pkg/asset/config"
	"github.com/openshift/appliance/pkg/asset/registry"
	"github.com/openshift/appliance/pkg/consts"
	"github.com/openshift/appliance/pkg/executer"
	"github.com/openshift/appliance/pkg/fileutil"
	"github.com/openshift/appliance/pkg/templates"
	"github.com/openshift/appliance/pkg/types"
	"github.com/sirupsen/logrus"
	"github.com/thedevsaddam/retry"
	"sigs.k8s.io/yaml"
)

const (
	// OcDefaultTries is the number of times to execute the oc command on failures
	OcDefaultTries = 5
	// OcDefaultRetryDelay is the time between retries
	OcDefaultRetryDelay = time.Second * 5
	// OcMirrorRetries is the number of times to retry the oc mirror command
	OcMirrorRetries = 5
	// OcMirrorRetryDelay is the time between oc mirror retries
	OcMirrorRetryDelay = time.Second * 5
	// QueryPattern formats the image names for a given release
	QueryPattern = ".references.spec.tags[] | .name + \" \" + .from.name"
)

const (
	templateGetImage     = "oc adm release info --image-for=%s --insecure=%t %s"
	templateExtractCmd   = "oc adm release extract --command=%s --to=%s %s"
	templateImageExtract = "oc image extract --path %s:%s --confirm %s"
	templateGetMetadata  = "oc adm release info %s -o json"
	ocMirror             = "oc-mirror --v2 --config=%s docker://127.0.0.1:%d --workspace=file://%s --src-tls-verify=false --dest-tls-verify=false --parallel-images=4 --parallel-layers=4 --retry-times=5 --log-level=debug"
	// ocMirrorDryRun is the command template for running oc-mirror in dry-run mode to generate mapping.txt
	ocMirrorDryRun = "oc-mirror --v2 --config=%s docker://127.0.0.1:%d --workspace=file://%s --src-tls-verify=false --dest-tls-verify=false --dry-run"
)

var (
	// stableReleaseVersionRegex matches stable/production release versions (stable, EC, RC)
	// Matches: x.y.z, x.y.z-ec.N, x.y.z-rc.N
	// Does not match: x.y.z-0.ci-*, x.y.z-0.nightly-* (development/test builds)
	stableReleaseVersionRegex = regexp.MustCompile(`^\d+\.\d+\.\d+(?:-(?:ec|rc)\.\d+)?$`)
)

// Release is the interface to use the oc command to the get image info
//
//go:generate mockgen -source=release.go -package=release -destination=mock_release.go
type Release interface {
	ExtractFile(image, filename string) (string, error)
	MirrorInstallImages() error
	GetImageFromRelease(imageName string) (string, error)
	ExtractCommand(command string, dest string) (string, error)
	GetMappingFile() ([]byte, error)
	GetArchitecture() (string, error)
	IsStableRelease() (bool, error)
	BundleVersion(releaseVersion string) (string, error)
}

type ReleaseConfig struct {
	Executer        executer.Executer
	EnvConfig       *config.EnvConfig
	ApplianceConfig *config.ApplianceConfig
	OSInterface     fileutil.OSInterface
}

type release struct {
	ReleaseConfig
	arch    *string
	version *string
}

// releaseInfo represents the structure of oc adm release info output
type releaseInfo struct {
	Config struct {
		Architecture string `json:"architecture"`
	} `json:"config"`
	Metadata struct {
		Version string `json:"version"`
	} `json:"metadata"`
}

// NewRelease is used to set up the executor to run oc commands
func NewRelease(config ReleaseConfig) Release {
	if config.Executer == nil {
		config.Executer = executer.NewExecuter()
	}
	if config.OSInterface == nil {
		config.OSInterface = &fileutil.OSFS{}
	}

	return &release{
		ReleaseConfig: config,
	}
}

// ExtractFile extracts the specified file from the given image name, and store it in the cache dir.
func (r *release) ExtractFile(image string, filename string) (string, error) {
	imagePullSpec, err := r.GetImageFromRelease(image)
	if err != nil {
		return "", err
	}

	path, err := r.extractFileFromImage(imagePullSpec, filename, r.EnvConfig.CacheDir)
	if err != nil {
		return "", err
	}
	return path, err
}

func (r *release) GetImageFromRelease(imageName string) (string, error) {
	cmd := fmt.Sprintf(templateGetImage, imageName, true, conv.Value(r.ApplianceConfig.Config.OcpRelease.URL))
	cmd = r.prependToolsPath(cmd)
	cmd = r.appendAuthFlag(cmd, "oc")

	logrus.Debugf("Fetching image from OCP release (%s)", cmd)
	image, err := r.execute(cmd)
	if err != nil {
		return "", err
	}

	// Fix incomplete image references from local registries
	image, err = r.fixImageReference(image, conv.Value(r.ApplianceConfig.Config.OcpRelease.URL))
	if err != nil {
		return "", err
	}

	return image, nil
}

// fixImageReference repairs incomplete image references returned by oc adm release info
// when querying local registries with custom ports. The oc command may return references
// like "registry.example.com@sha256:..." which are missing the port and repository path.
// This function reconstructs the full reference from the release URL.
func (r *release) fixImageReference(imageRef, releaseURL string) (string, error) {
	// Check if this looks like an incomplete reference (has @ but no / after the hostname)
	// Example: "virthost.ostest.test.metalkube.org@sha256:abc123"
	if strings.Contains(imageRef, "@") && !strings.Contains(strings.Split(imageRef, "@")[0], "/") {
		logrus.Debugf("Detected incomplete image reference: %s", imageRef)

		// Extract digest from the incomplete reference
		parts := strings.SplitN(imageRef, "@", 2)
		if len(parts) != 2 {
			return imageRef, nil // Return as-is if we can't parse it
		}
		digest := parts[1]

		// Extract registry/port/repo from release URL
		// Example: "virthost.ostest.test.metalkube.org:5000/openshift/release-images:tag"
		// We want: "virthost.ostest.test.metalkube.org:5000/openshift/release-images"
		releaseRef := releaseURL

		// Remove tag or digest from release URL
		if idx := strings.LastIndex(releaseRef, ":"); idx > strings.LastIndex(releaseRef, "/") {
			releaseRef = releaseRef[:idx]
		}
		if idx := strings.Index(releaseRef, "@"); idx != -1 {
			releaseRef = releaseRef[:idx]
		}

		// Reconstruct full image reference
		fixedRef := fmt.Sprintf("%s@%s", releaseRef, digest)
		logrus.Debugf("Fixed image reference: %s -> %s", imageRef, fixedRef)
		return fixedRef, nil
	}

	return imageRef, nil
}

func (r *release) extractFileFromImage(image, file, outputDir string) (string, error) {
	cmd := fmt.Sprintf(templateImageExtract, file, outputDir, image)
	cmd = r.prependToolsPath(cmd)
	cmd = r.appendAuthFlag(cmd, "oc")
	logrus.Debugf("extracting %s to %s, %s", file, outputDir, cmd)
	_, err := retry.Do(OcDefaultTries, OcDefaultRetryDelay, r.execute, cmd)
	if err != nil {
		return "", err
	}
	// Make sure file exists after extraction
	p := filepath.Join(outputDir, path.Base(file))
	if _, err = r.OSInterface.Stat(p); err != nil {
		logrus.Debugf("File %s was not found, err %s", file, err.Error())
		return "", err
	}

	return p, nil
}

func (r *release) ExtractCommand(command string, dest string) (string, error) {
	cmd := fmt.Sprintf(templateExtractCmd, command, dest, *r.ApplianceConfig.Config.OcpRelease.URL)
	cmd = r.prependToolsPath(cmd)
	cmd = r.appendAuthFlag(cmd, "oc")
	logrus.Debugf("extracting %s to %s, %s", command, dest, cmd)
	stdout, err := r.execute(cmd)
	if err != nil {
		return "", err
	}
	return stdout, nil
}

func (r *release) execute(command string) (string, error) {
	stdout, err := r.Executer.Execute(command)
	if err == nil {
		return config.SanitizeOutput(stdout), nil
	}
	logrus.Debugf("command execution attempt failed: %s", err.Error())
	return "", err
}

func (r *release) mirrorImages(imageSetFile, blockedImages, additionalImages, operators string) error {
	var tempDir string

	isStable, err := r.IsStableRelease()
	if err != nil {
		return err
	}

	// If a mirror path is provided in appliance-config, use it directly instead of running oc-mirror
	var mirrorPath string
	if r.ApplianceConfig.Config.MirrorPath != nil {
		mirrorPath = *r.ApplianceConfig.Config.MirrorPath
	}

	if mirrorPath == "" {
		// Normal mirroring flow - run oc-mirror
		if err := templates.RenderTemplateFile(
			imageSetFile,
			templates.GetImageSetTemplateData(r.ApplianceConfig, blockedImages, additionalImages, operators),
			r.EnvConfig.TempDir); err != nil {
			return err
		}

		imageSetFilePath, err := filepath.Abs(templates.GetFilePathByTemplate(imageSetFile, r.EnvConfig.TempDir))
		if err != nil {
			return err
		}

		if err := r.disableSigstoreForRelevantRegistries(); err != nil {
			return err
		}

		tempDir = filepath.Join(r.EnvConfig.TempDir, "oc-mirror")
		registryPort := conv.Value(r.ApplianceConfig.Config.ImageRegistry.Port)
		cmd := fmt.Sprintf(ocMirror, imageSetFilePath, registryPort, tempDir)
		cmd = r.prependToolsPath(cmd)
		cmd = r.appendAuthFlag(cmd, "oc-mirror")

		if !isStable {
			// For CI/nightly builds, add --ignore-release-signature flag
			cmd += " --ignore-release-signature"
			logrus.Info("CI/Nightly release found - signature-configmap.yaml will not be generated. Setting --ignore-release-signature")
		} else {
			logrus.Debug("Stable release found - signature-configmap.yaml will be generated for image signature verification")
		}

		logrus.Debugf("Fetching image from OCP release (%s)", cmd)
		results, err := retry.Do(OcMirrorRetries, OcMirrorRetryDelay, r.execute, cmd)
		if err != nil {
			return fmt.Errorf("%.wfailed to mirror container images", err)
		}
		logrus.Debugf("mirroring result: %s", results[0].(string))
	} else {
		logrus.Infof("Using pre-mirrored images from: %s", mirrorPath)
		tempDir = mirrorPath
		if isStable {
			logrus.Info("Pre-mirrored path provided for stable release - signature-configmap.yaml should be present")
		}
	}

	// Copy generated yaml files to cache dir (works for both mirror path and oc-mirror output)
	if err := r.copyOutputYamls(tempDir, r.ApplianceConfig.Config.EnableInteractiveFlow); err != nil {
		return err
	}

	// Copy mapping file (works for both mirror path and oc-mirror output)
	if err := r.copyMappingFile(tempDir); err != nil {
		return err
	}

	return nil
}

func (r *release) copyMappingFile(ocMirrorDir string) error {
	mappingFiles, err := filepath.Glob(filepath.Join(ocMirrorDir, fmt.Sprintf("results-*/%s", consts.OcMirrorMappingFileName)))
	if err != nil {
		return err
	}

	// The slice returned from Glob will have a single filename when running the application, but it will be empty when running the unit-tests since they don't create the files "oc mirror" generates
	for _, mappingFile := range mappingFiles {
		if err := fileutil.CopyFile(mappingFile, filepath.Join(r.EnvConfig.CacheDir, consts.OcMirrorMappingFileName)); err != nil {
			return err
		}
	}

	return nil
}

func (r *release) copyOutputYamls(ocMirrorDir string, enableInteractiveFlow *bool) error {
	// If interactive flow is enabled, use localhost as registry domain, otherwise use the default registry domain
	var registryDomain string
	if conv.Value(enableInteractiveFlow) {
		registryDomain = "localhost"
	} else {
		registryDomain = registry.RegistryDomain
	}

	// Get all yaml files from the oc-mirror output
	yamlPaths, err := filepath.Glob(filepath.Join(ocMirrorDir, "working-dir", consts.OcMirrorResourcesDir, "*.yaml"))
	if err != nil {
		return err
	}
	// Iterate over all yaml files and replace the localhost with the internal registry URI
	for _, yamlPath := range yamlPaths {
		logrus.Debugf("Copying ymals from oc-mirror output: %s", yamlPath)
		yamlBytes, err := r.OSInterface.ReadFile(yamlPath)
		if err != nil {
			return err
		}

		// Replace localhost with internal registry URI
		buildRegistryURI := fmt.Sprintf("127.0.0.1:%d", conv.Value(r.ApplianceConfig.Config.ImageRegistry.Port))
		internalRegistryURI := fmt.Sprintf("%s:%d", registryDomain, registry.RegistryPort)
		newYaml := strings.ReplaceAll(string(yamlBytes), buildRegistryURI, internalRegistryURI)

		// Add IDMS entry for local registry mirror if using a custom release URL
		if filepath.Base(yamlPath) == "idms-oc-mirror.yaml" {
			newYaml, err = r.addLocalRegistryIDMS(newYaml, internalRegistryURI)
			if err != nil {
				return err
			}
		}

		// Write edited yamls to cache
		if err = r.OSInterface.MkdirAll(filepath.Join(r.EnvConfig.CacheDir, consts.OcMirrorResourcesDir), os.ModePerm); err != nil {
			return err
		}
		destYamlPath := filepath.Join(r.EnvConfig.CacheDir, consts.OcMirrorResourcesDir, filepath.Base(yamlPath))
		if err = r.OSInterface.WriteFile(destYamlPath, []byte(newYaml), os.ModePerm); err != nil {
			return err
		}
	}

	return nil
}

// addLocalRegistryIDMS adds an IDMS entry for the local registry mirror when using
// a custom release URL (not upstream quay.io). This ensures that pulls from the
// registry mirror are redirected to the appliance's internal registry.
func (r *release) addLocalRegistryIDMS(yamlContent, internalRegistryURI string) (string, error) {
	releaseURL := conv.Value(r.ApplianceConfig.Config.OcpRelease.URL)

	// Check if using a custom registry (not upstream quay.io)
	if !strings.Contains(releaseURL, "quay.io") && !strings.Contains(releaseURL, "registry.ci.openshift.org") {
		// Extract registry host:port from release URL
		localRegistry := releaseURL
		// Remove digest if present
		if idx := strings.Index(localRegistry, "@"); idx != -1 {
			localRegistry = localRegistry[:idx]
		}
		// Remove tag if present (after last colon that comes after last slash)
		if lastSlash := strings.LastIndex(localRegistry, "/"); lastSlash != -1 {
			if lastColon := strings.LastIndex(localRegistry[lastSlash:], ":"); lastColon != -1 {
				localRegistry = localRegistry[:lastSlash+lastColon]
			}
		}

		// Extract just the registry host:port (without repository path)
		registryHost := localRegistry
		if idx := strings.Index(localRegistry, "/"); idx != -1 {
			registryHost = localRegistry[:idx]
		}

		logrus.Infof("Adding IDMS entry for registry mirror: %s -> %s", registryHost, internalRegistryURI)

		// Append IDMS entry for registry mirror
		// This maps all pulls from the registry mirror to the appliance's internal registry
		additionalIDMS := fmt.Sprintf(`---
apiVersion: config.openshift.io/v1
kind: ImageDigestMirrorSet
metadata:
  name: local-registry-mirror
spec:
  imageDigestMirrors:
  - mirrors:
    - %s
    source: %s
`, internalRegistryURI, registryHost)

		return yamlContent + "\n" + additionalIDMS, nil
	}

	return yamlContent, nil
}

func (r *release) generateImagesList(images *[]types.Image) string {
	if images == nil {
		return ""
	}

	var result strings.Builder
	obj, err := yaml.Marshal(images)
	if err != nil {
		return ""
	}
	result.WriteString(indent.String("    ", string(obj)))
	return result.String()
}

// operatorForMirror mirrors types.Operator for oc-mirror config generation, adding
// fields that are derived at mirror time rather than part of the appliance config input.
type operatorForMirror struct {
	Catalog  string             `json:"catalog"`
	Packages []packageForMirror `json:"packages"`
}

// packageForMirror mirrors types.IncludePackage, adding DefaultChannel.
type packageForMirror struct {
	types.IncludePackage `json:",inline"`
	DefaultChannel       string `json:"defaultChannel,omitempty"`
}

// forMirror converts operators into the shape written to the oc-mirror config,
// explicitly setting DefaultChannel when a package includes a single channel. This
// avoids an oc-mirror error that occurs when the catalog's default channel does not
// match the only channel being mirrored.
func forMirror(operators []types.Operator) []operatorForMirror {
	result := make([]operatorForMirror, len(operators))
	for i, op := range operators {
		packages := make([]packageForMirror, len(op.Packages))
		for j, pkg := range op.Packages {
			out := packageForMirror{IncludePackage: pkg}
			if len(pkg.Channels) == 1 {
				out.DefaultChannel = pkg.Channels[0].Name
			}
			packages[j] = out
		}
		result[i] = operatorForMirror{
			Catalog:  op.Catalog,
			Packages: packages,
		}
	}
	return result
}

func (r *release) generateOperatorsList(operators *[]types.Operator) string {
	if operators == nil {
		return ""
	}
	var result strings.Builder
	obj, err := yaml.Marshal(forMirror(*operators))
	if err != nil {
		return ""
	}
	result.WriteString(indent.String("    ", string(obj)))
	return result.String()
}

func (r *release) MirrorInstallImages() error {
	return r.mirrorImages(
		consts.ImageSetTemplateFile,
		r.generateImagesList(r.ApplianceConfig.Config.BlockedImages),
		r.generateImagesList(r.ApplianceConfig.Config.AdditionalImages),
		r.generateOperatorsList(r.ApplianceConfig.Config.Operators),
	)
}

// GetMappingFile runs oc mirror in dry-run mode to generate and return the mapping.txt file content.
// mapping.txt is only generated with --dry-run flag.
func (r *release) GetMappingFile() ([]byte, error) {
	// Render the imageset template
	if err := templates.RenderTemplateFile(
		consts.ImageSetTemplateFile,
		templates.GetImageSetTemplateData(r.ApplianceConfig,
			r.generateImagesList(r.ApplianceConfig.Config.BlockedImages),
			r.generateImagesList(r.ApplianceConfig.Config.AdditionalImages),
			r.generateOperatorsList(r.ApplianceConfig.Config.Operators)),
		r.EnvConfig.TempDir); err != nil {
		return nil, err
	}

	imageSetFilePath, err := filepath.Abs(templates.GetFilePathByTemplate(consts.ImageSetTemplateFile, r.EnvConfig.TempDir))
	if err != nil {
		return nil, err
	}

	dryRunDir := filepath.Join(r.EnvConfig.TempDir, "oc-mirror-dry-run")
	registryPort := conv.Value(r.ApplianceConfig.Config.ImageRegistry.Port)
	dryRunCmd := fmt.Sprintf(ocMirrorDryRun, imageSetFilePath, registryPort, dryRunDir)
	dryRunCmd = r.prependToolsPath(dryRunCmd)
	dryRunCmd = r.appendAuthFlag(dryRunCmd, "oc-mirror")

	// Add --ignore-release-signature for CI/nightly builds to avoid signature verification errors
	isStable, err := r.IsStableRelease()
	if err != nil {
		return nil, err
	}
	if !isStable {
		dryRunCmd += " --ignore-release-signature"
	}

	logrus.Debugf("Running oc mirror dry-run to generate mapping file (%s)", dryRunCmd)
	result, err := r.execute(dryRunCmd)
	logrus.Debugf("dry-run result: %s", result)
	if err != nil {
		return nil, err
	}

	// Find and read the mapping file from dry-run output
	// In dry-run mode, oc-mirror puts the mapping file in working-dir/dry-run/mapping.txt
	mappingFilePath := filepath.Join(dryRunDir, "working-dir", "dry-run", consts.OcMirrorMappingFileName)

	return r.OSInterface.ReadFile(mappingFilePath)
}

// getMetadata fetches release metadata (architecture and version) if not already cached.
// This lazy loading approach avoids redundant oc adm release info calls by fetching both
// architecture and version in a single JSON command execution.
func (r *release) getMetadata() error {
	if r.arch != nil && r.version != nil {
		return nil
	}

	cmd := fmt.Sprintf(templateGetMetadata, conv.Value(r.ApplianceConfig.Config.OcpRelease.URL))
	cmd = r.prependToolsPath(cmd)
	cmd = r.appendAuthFlag(cmd, "oc")
	logrus.Debugf("Fetching architecture and version from OCP release (%s)", cmd)

	output, err := r.execute(cmd)
	if err != nil {
		return err
	}

	var metadata releaseInfo
	if err := json.Unmarshal([]byte(output), &metadata); err != nil {
		return fmt.Errorf("failed to parse release metadata JSON: %w", err)
	}

	architecture := metadata.Config.Architecture
	version := metadata.Metadata.Version

	// Convert to RpmArch if architecture is defined (amd64 -> x86_64, arm64 -> aarch64)
	if architecture != "" {
		architecture = arch.RpmArch(architecture)
	}

	r.arch = &architecture
	r.version = &version

	return nil
}

// GetArchitecture retrieves the CPU architecture from the release metadata.
// Uses lazy loading to avoid redundant external calls.
func (r *release) GetArchitecture() (string, error) {
	if err := r.getMetadata(); err != nil {
		return "", err
	}
	return *r.arch, nil
}

// IsStableRelease checks if the release is a stable/production release by validating the version string.
// Stable releases match pattern: x.y.z, x.y.z-ec.N, x.y.z-rc.N
// Returns true for stable/EC/RC releases, false for CI/nightly development builds.
// Uses lazy loading to avoid redundant external calls.
func (r *release) IsStableRelease() (bool, error) {
	if err := r.getMetadata(); err != nil {
		return false, err
	}
	return stableReleaseVersionRegex.MatchString(*r.version), nil
}

// BundleVersion returns the version used to name the release bundle image.
// Stable/EC/RC versions are arch-qualified: the InternalReleaseImage API
// requires a suffix after x.y.z, which CI and nightly versions already have.
// Both the bundle pushed to the registry and the InternalReleaseImage manifest
// must use this value, otherwise the two names do not match.
func (r *release) BundleVersion(releaseVersion string) (string, error) {
	isStable, err := r.IsStableRelease()
	if err != nil {
		return "", fmt.Errorf("failed to determine if release is stable: %w", err)
	}
	if !isStable {
		return releaseVersion, nil
	}

	arch, err := r.GetArchitecture()
	if err != nil {
		return "", fmt.Errorf("failed to get architecture from release metadata: %w", err)
	}
	return fmt.Sprintf("%s-%s", releaseVersion, arch), nil
}

// prependToolsPath prepends the tools directory path to the oc/oc-mirror command if configured.
func (r *release) prependToolsPath(cmd string) string {
	toolsPath := r.EnvConfig.ToolsPath
	if toolsPath == "" {
		return cmd
	}
	newCmd := fmt.Sprintf("%s/%s", toolsPath, cmd)
	return newCmd
}

// appendAuthFlag appends the appropriate authentication flag to a command based on the tool.
// For oc commands, appends --registry-config. For oc-mirror commands, appends --authfile.
func (r *release) appendAuthFlag(cmd, tool string) string {
	if r.EnvConfig.RegistryAuthFile == "" {
		return cmd
	}

	switch tool {
	case "oc":
		return fmt.Sprintf("%s --registry-config=%s", cmd, r.EnvConfig.RegistryAuthFile)
	case "oc-mirror":
		return fmt.Sprintf("%s --authfile=%s", cmd, r.EnvConfig.RegistryAuthFile)
	default:
		return cmd
	}
}
