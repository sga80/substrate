// Copyright 2026 The Agent Substrate Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package steps

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"

	atev1 "go.ate.dev/substrate/api/infra/k8s/ate/v1"
	"go.ate.dev/substrate/cmd/ate-setup/internal/kube"
	"go.ate.dev/substrate/cmd/ate-setup/internal/log"
	"go.ate.dev/substrate/cmd/ate-setup/internal/render"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
)

const (
	firecrackerAssetsPrefix          = "firecracker-assets"
	firecrackerSandboxConfigTemplate = "manifests/ate-install/sandboxconfig-firecracker.yaml.tmpl"

	// defaultFirecrackerVersion pins the firecracker release downloaded from
	// GitHub and the firecracker-ci kernel bucket (keyed by major.minor only,
	// derived below so there is one version to bump, not two that can drift).
	defaultFirecrackerVersion   = "v1.14.4"
	defaultFirecrackerReleaseBaseURL = "https://github.com"

	// firecrackerCIBucketURL hosts prebuilt guest kernels Firecracker's own CI
	// tests against. firecrackerKernelMajorMinor is the kernel line to fetch;
	// the bucket is keyed by major.minor, not the exact patch, so the newest
	// matching patch build is resolved at assemble time.
	firecrackerCIBucketURL      = "https://s3.amazonaws.com/spec.ccfc.min"
	firecrackerKernelMajorMinor = "5.10"

	firecrackerAssetStampFile = ".asset-versions"
	maxFirecrackerAssetBytes  int64 = 256 << 20

	// firecrackerRootfsImageName is the local file name of the rootfs ext4
	// image, alongside firecrackerAssets in each arch's outDir.
	firecrackerRootfsImageName = "rootfs.ext4"

	firecrackerRootfsImageSizeMiB = 64
)

// firecrackerSupportedArches are the architectures the template pins digests for.
var firecrackerSupportedArches = []string{"amd64", "arm64"}

// firecrackerAssets are the local file names assembled under
// bin/firecracker-assets/<arch>/.
var firecrackerAssets = []string{"firecracker", "vmlinux"}

// firecrackerTemplateAssetFiles maps each asset key in
// sandboxconfig-firecracker.yaml.tmpl to the local file name assembled
// alongside it.
var firecrackerTemplateAssetFiles = map[string]string{
	"firecracker": "firecracker",
	"kernel":      "vmlinux",
}

// FirecrackerPrepared holds the validated target bucket and per-architecture
// asset digests assembled by PrepareFirecrackerVMDeps before the cluster is
// touched.
type FirecrackerPrepared struct {
	bucket  string
	digests map[string]map[string]string // arch -> local file name -> sha256
}

// firecrackerArches returns the architectures to assemble and stage: only the
// host architecture on Kind (where nodes always match runtime.GOARCH), and
// both amd64 and arm64 on non-Kind clusters.
func (e *Env) firecrackerArches() []string {
	if e.Cfg != nil && e.Cfg.Kind {
		return []string{runtime.GOARCH}
	}
	return firecrackerSupportedArches
}

// PrepareFirecrackerVMDeps validates the firecracker prerequisites, assembles
// the firecracker binary and guest kernel locally (downloading and verifying
// them against sandboxConfigTemplate's pinned digests), and on non-Kind
// clusters uploads them to GCS before any cluster resources are modified.
func (e *Env) PrepareFirecrackerVMDeps(ctx context.Context) (*FirecrackerPrepared, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	log.Step("prepare_firecracker_deps")

	// The same shared asset bucket microVM uses (ate-snapshots on Kind,
	// <BucketName>-assets on GKE): one bucket, one prefix per sandbox class.
	bucket, err := e.checkMicroVMDeps()
	if err != nil {
		return nil, err
	}
	digests, err := loadFirecrackerAssetDigests(e.Cfg.Manifest("sandboxconfig-firecracker.yaml.tmpl"))
	if err != nil {
		return nil, err
	}

	for _, arch := range e.firecrackerArches() {
		outDir := e.Cfg.Path("bin", firecrackerAssetsPrefix, arch)
		wantStamp := firecrackerAssetStamp(arch, defaultFirecrackerVersion)
		needAssemble, stale, err := firecrackerAssetsNeedAssemble(outDir, wantStamp, digests[arch])
		if err != nil {
			return nil, err
		}
		if stale {
			log.Infof("Asset set in %s is stale; re-assembling.", outDir)
		}
		if needAssemble {
			log.Infof("Assembling firecracker assets into %s (arch=%s)...", outDir, arch)
			if err := assembleFirecrackerAssets(ctx, defaultFirecrackerReleaseBaseURL, firecrackerCIBucketURL, outDir, arch, defaultFirecrackerVersion, digests[arch]); err != nil {
				return nil, err
			}
		} else {
			log.Infof("Assets already present in %s; skipping assemble.", outDir)
		}

		// Deliberately not part of firecrackerAssets/digests or the staging
		// step below: nothing to pin a content digest against yet.
		if err := e.ensureFirecrackerRootfsImage(ctx, filepath.Join(outDir, firecrackerRootfsImageName), []byte(firecrackerRootfsPlaceholderInit)); err != nil {
			return nil, err
		}
	}

	if !e.Cfg.Kind {
		log.Infof("Uploading assets to gs://%s/%s/ ...", bucket, firecrackerAssetsPrefix)
		if err := e.stageFirecrackerAssetsToGCS(ctx, bucket, digests); err != nil {
			return nil, err
		}
	}
	return &FirecrackerPrepared{bucket: bucket, digests: digests}, nil
}

// loadFirecrackerAssetDigests reads the expected per-architecture SHA-256
// digests for firecrackerAssets from the default version of
// sandboxconfig-firecracker.yaml.tmpl.
func loadFirecrackerAssetDigests(tmplPath string) (map[string]map[string]string, error) {
	rendered, err := render.Template(
		tmplPath,
		map[string]string{
			"BUCKET_SCHEME":     "gs",
			"ASSET_BUCKET_NAME": "placeholder",
		},
		nil,
	)
	if err != nil {
		return nil, err
	}
	objs, err := kube.DecodeManifestBytes(rendered)
	if err != nil {
		return nil, err
	}
	if len(objs) != 1 {
		return nil, fmt.Errorf("%s decoded to %d objects, want 1", tmplPath, len(objs))
	}
	var sc atev1.SandboxConfig
	if err := k8sruntime.DefaultUnstructuredConverter.FromUnstructured(objs[0].Object, &sc); err != nil {
		return nil, fmt.Errorf("decoding %s: %w", tmplPath, err)
	}
	defaultVer, ok := sc.Spec.DefaultVersionConfig()
	if !ok {
		return nil, fmt.Errorf("%s has no enabled version matching defaultVersion %q", tmplPath, sc.Spec.DefaultVersion)
	}

	out := make(map[string]map[string]string, len(firecrackerSupportedArches))
	for _, arch := range firecrackerSupportedArches {
		archAssets, ok := defaultVer.Assets[arch]
		if !ok {
			return nil, fmt.Errorf("%s default version %q has no assets for arch %q", tmplPath, defaultVer.Name, arch)
		}
		files := make(map[string]string, len(firecrackerTemplateAssetFiles))
		for tmplKey, fileName := range firecrackerTemplateAssetFiles {
			af, ok := archAssets[tmplKey]
			if !ok || af.SHA256 == "" {
				return nil, fmt.Errorf("%s default version %q arch %q missing sha256 for %q", tmplPath, defaultVer.Name, arch, tmplKey)
			}
			wantSuffix := fmt.Sprintf("/%s/%s/%s", firecrackerAssetsPrefix, arch, af.SHA256)
			if !strings.HasSuffix(af.URL, wantSuffix) {
				return nil, fmt.Errorf("%s default version %q arch %q %q url %q does not end with %q", tmplPath, defaultVer.Name, arch, tmplKey, af.URL, wantSuffix)
			}
			files[fileName] = af.SHA256
		}
		out[arch] = files
	}
	return out, nil
}

// applyFirecrackerSandboxConfig stages the assembled firecracker binary and
// guest kernel into in-cluster rustfs on Kind and applies the cluster-wide
// `firecracker` SandboxConfig.
func (e *Env) applyFirecrackerSandboxConfig(ctx context.Context, prep *FirecrackerPrepared) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	log.Step("deploy_firecracker_sandboxconfig")

	if e.Cfg.Kind {
		log.Infof("Staging assets to in-cluster rustfs bucket %s (%s/)...", prep.bucket, firecrackerAssetsPrefix)
		if err := e.stageFirecrackerAssetsToRustfs(ctx, prep.bucket, prep.digests); err != nil {
			return err
		}
	}

	log.Infof("Applying firecracker SandboxConfig from %s...", firecrackerSandboxConfigTemplate)
	rendered, err := render.Template(
		e.Cfg.Manifest("sandboxconfig-firecracker.yaml.tmpl"),
		map[string]string{
			"BUCKET_SCHEME":     e.microVMBucketScheme(),
			"ASSET_BUCKET_NAME": prep.bucket,
		},
		nil,
	)
	if err != nil {
		return err
	}
	if err := e.Kube.ApplyBytes(ctx, rendered); err != nil {
		return err
	}
	log.Infof("Done. Installed cluster-wide firecracker SandboxConfig.")
	return nil
}

func firecrackerAssetStamp(arch, version string) string {
	return fmt.Sprintf("arch=%s\nfirecracker=%s\n", arch, version)
}

func checkFirecrackerAssets(outDir string) error {
	for _, f := range firecrackerAssets {
		if fi, err := os.Stat(filepath.Join(outDir, f)); err != nil || !fi.Mode().IsRegular() {
			return fmt.Errorf("missing asset %s/%s", outDir, f)
		}
	}
	return nil
}

func verifyFirecrackerAssetDigests(outDir string, digests map[string]string) error {
	if len(digests) == 0 {
		return fmt.Errorf("no pinned firecracker asset digests")
	}
	var mismatches []string
	for _, f := range firecrackerAssets {
		p := filepath.Join(outDir, f)
		got, err := fileSHA256(p)
		if err != nil {
			return err
		}
		if want := digests[f]; got != want {
			mismatches = append(mismatches, fmt.Sprintf("%s: got %s, want %s", f, got, want))
		}
	}
	if len(mismatches) > 0 {
		return fmt.Errorf("firecracker asset sha256 mismatch in %s (pinned in %s):\n  %s",
			outDir, firecrackerSandboxConfigTemplate, strings.Join(mismatches, "\n  "))
	}
	return nil
}

func firecrackerAssetsNeedAssemble(outDir, wantStamp string, digests map[string]string) (needAssemble, stale bool, err error) {
	if err := checkFirecrackerAssets(outDir); err != nil {
		return true, false, nil
	}
	got, err := os.ReadFile(filepath.Join(outDir, firecrackerAssetStampFile))
	if err != nil || string(got) != wantStamp {
		return true, true, nil
	}
	if err := verifyFirecrackerAssetDigests(outDir, digests); err != nil {
		return false, false, err
	}
	return false, false, nil
}

// firecrackerReleaseArch maps a Go arch name to Firecracker's own release
// naming (aarch64/x86_64), used in both the GitHub release asset name and the
// firecracker-ci kernel bucket's key prefix.
func firecrackerReleaseArch(arch string) (string, error) {
	switch arch {
	case "arm64":
		return "aarch64", nil
	case "amd64":
		return "x86_64", nil
	default:
		return "", fmt.Errorf("unsupported arch %q", arch)
	}
}

// assembleFirecrackerAssets downloads the firecracker release tarball and the
// matching firecracker-ci guest kernel for arch into outDir, verifies the
// SHA-256 digests against digests, and writes the asset-versions stamp last.
func assembleFirecrackerAssets(ctx context.Context, releaseBaseURL, kernelBucketURL, outDir, arch, version string, digests map[string]string) error {
	fcArch, err := firecrackerReleaseArch(arch)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return fmt.Errorf("while creating %s: %w", outDir, err)
	}

	// Remove any existing stamp before mutating files in outDir so a failed
	// run leaves an unstamped directory that the next run will re-assemble.
	stampPath := filepath.Join(outDir, firecrackerAssetStampFile)
	_ = os.Remove(stampPath)

	workDir, err := os.MkdirTemp(outDir, ".assemble-*")
	if err != nil {
		return fmt.Errorf("while creating temporary directory in %s: %w", outDir, err)
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	baseURL := strings.TrimSuffix(releaseBaseURL, "/")
	fcURL := fmt.Sprintf("%s/firecracker-microvm/firecracker/releases/download/%s/firecracker-%s-%s.tgz",
		baseURL, version, version, fcArch)
	log.Infof(">> Downloading firecracker %s (%s)...", version, fcArch)
	fcTmp := filepath.Join(workDir, "firecracker")
	if err := downloadAndExtractFirecrackerTarGz(ctx, fcURL, version, fcArch, fcTmp); err != nil {
		return err
	}
	if err := os.Rename(fcTmp, filepath.Join(outDir, "firecracker")); err != nil {
		return err
	}

	kernelURL, err := resolveFirecrackerKernelURL(ctx, kernelBucketURL, version, fcArch)
	if err != nil {
		return err
	}
	log.Infof(">> Downloading guest kernel %s...", kernelURL)
	kernelTmp := filepath.Join(workDir, "vmlinux")
	if err := downloadToFile(ctx, kernelURL, kernelTmp, 0o644); err != nil {
		return err
	}
	if err := os.Rename(kernelTmp, filepath.Join(outDir, "vmlinux")); err != nil {
		return err
	}

	if err := checkFirecrackerAssets(outDir); err != nil {
		return err
	}
	if err := verifyFirecrackerAssetDigests(outDir, digests); err != nil {
		return err
	}
	if err := os.WriteFile(stampPath, []byte(firecrackerAssetStamp(arch, version)), 0o644); err != nil {
		return fmt.Errorf("while writing %s: %w", stampPath, err)
	}
	log.Infof(">> Assets assembled in %s.", outDir)
	return nil
}

// downloadAndExtractFirecrackerTarGz downloads fcURL (a gzipped tar) and
// extracts the single firecracker binary it holds
// (release-<version>-<fcArch>/firecracker-<version>-<fcArch>) to dstPath.
func downloadAndExtractFirecrackerTarGz(ctx context.Context, fcURL, version, fcArch, dstPath string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fcURL, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("while downloading %s: %w", fcURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("while downloading %s: unexpected HTTP status %s", fcURL, resp.Status)
	}

	gzr, err := gzip.NewReader(resp.Body)
	if err != nil {
		return fmt.Errorf("while decompressing %s: %w", fcURL, err)
	}
	defer gzr.Close()

	want := fmt.Sprintf("release-%s-%s/firecracker-%s-%s", version, fcArch, version, fcArch)
	tr := tar.NewReader(gzr)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			return fmt.Errorf("while extracting %s: %q not found in archive", fcURL, want)
		}
		if err != nil {
			return fmt.Errorf("while extracting %s: %w", fcURL, err)
		}
		name := strings.TrimPrefix(hdr.Name, "./")
		if hdr.Typeflag != tar.TypeReg || name != want {
			continue
		}
		return writeStreamToFile(dstPath, 0o755, io.LimitReader(tr, maxFirecrackerAssetBytes+1))
	}
}

// firecrackerRootfsInitPath is where the rootfs's PID-1 binary lands inside
// the image, matching the Rust POC's own Dockerfile convention
// (cp .../guest-init /rootfs-staging/init).
const firecrackerRootfsInitPath = "init"

// firecrackerRootfsPlaceholderInit is not fc-agent: a plain, non-functional
// stand-in occupying /init so the ext4-assembly mechanism (staging,
// mkfs.ext4 -d, permissions) can be built and exercised before fc-agent
// exists as a buildable artifact.
const firecrackerRootfsPlaceholderInit = "#!/bin/sh\n# placeholder for fc-agent; not a working init\nexit 1\n"

// ensureFirecrackerRootfsImage creates an ext4-formatted image at dstPath,
// populated with initContent at firecrackerRootfsInitPath, if one isn't
// there yet. It only runs on Linux: ate-setup can run from a macOS dev
// machine too (this is iterated inside the Lima VM instead, the same way
// the Rust POC routed anything Linux-only through a real Linux build stage
// rather than trying to cross-build it), and mkfs.ext4 has no macOS
// equivalent. On any other GOOS this logs and returns nil rather than
// failing the whole prepare step.
func (e *Env) ensureFirecrackerRootfsImage(ctx context.Context, dstPath string, initContent []byte) error {
	if runtime.GOOS != "linux" {
		log.Infof("Skipping rootfs ext4 assembly on GOOS=%s; run ate-setup from Linux (e.g. inside the fcvm Lima VM) to build it.", runtime.GOOS)
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := os.Stat(dstPath); err == nil {
		log.Infof("Rootfs image already present at %s; skipping.", dstPath)
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("while checking %s: %w", dstPath, err)
	}

	if _, err := exec.LookPath("mkfs.ext4"); err != nil {
		return fmt.Errorf("'mkfs.ext4' is required to build the firecracker rootfs image but was not found in PATH: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return fmt.Errorf("while creating %s: %w", filepath.Dir(dstPath), err)
	}

	stagingDir, err := os.MkdirTemp(filepath.Dir(dstPath), ".rootfs-staging-*")
	if err != nil {
		return fmt.Errorf("while creating rootfs staging dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(stagingDir) }()

	initPath := filepath.Join(stagingDir, firecrackerRootfsInitPath)
	if err := os.WriteFile(initPath, initContent, 0o755); err != nil {
		return fmt.Errorf("while writing %s: %w", initPath, err)
	}

	tmpPath := dstPath + ".tmp"
	_ = os.Remove(tmpPath)

	log.Infof("Creating %d MiB ext4 rootfs image at %s...", firecrackerRootfsImageSizeMiB, dstPath)
	f, err := os.Create(tmpPath)
	if err != nil {
		return fmt.Errorf("while creating %s: %w", tmpPath, err)
	}
	// A sparse file: mkfs.ext4 only touches metadata blocks plus whatever
	// -d stages, so this never actually allocates firecrackerRootfsImageSizeMiB
	// on disk.
	truncErr := f.Truncate(int64(firecrackerRootfsImageSizeMiB) << 20)
	closeErr := f.Close()
	if truncErr != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("while sizing %s: %w", tmpPath, truncErr)
	}
	if closeErr != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("while closing %s: %w", tmpPath, closeErr)
	}

	cmd := exec.CommandContext(ctx, "mkfs.ext4", "-q", "-F", "-d", stagingDir, tmpPath)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("while formatting %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return fmt.Errorf("while finalizing %s: %w", dstPath, err)
	}
	log.Infof(">> Rootfs image created at %s.", dstPath)
	return nil
}

// firecrackerKernelListing is the subset of an S3 ListBucketResult this
// package reads to resolve the newest matching kernel build.
type firecrackerKernelListing struct {
	Contents []struct {
		Key string `xml:"Key"`
	} `xml:"Contents"`
}

// resolveFirecrackerKernelURL finds the newest firecracker-ci guest kernel
// build for the given firecracker version's minor line (the bucket is keyed
// by major.minor, not the exact firecracker patch) and arch, and returns its
// full download URL.
func resolveFirecrackerKernelURL(ctx context.Context, kernelBucketURL, version, fcArch string) (string, error) {
	kernelBucketURL = strings.TrimSuffix(kernelBucketURL, "/")
	minor := version
	if i := strings.LastIndex(version, "."); i >= 0 {
		minor = version[:i]
	}
	prefix := fmt.Sprintf("firecracker-ci/%s/%s/vmlinux-%s", minor, fcArch, firecrackerKernelMajorMinor)
	listURL := fmt.Sprintf("%s?prefix=%s&list-type=2", kernelBucketURL, prefix)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, listURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("while listing %s: %w", listURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("while listing %s: unexpected HTTP status %s", listURL, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("while reading %s: %w", listURL, err)
	}
	var listing firecrackerKernelListing
	if err := xml.Unmarshal(body, &listing); err != nil {
		return "", fmt.Errorf("while parsing %s: %w", listURL, err)
	}

	exact := prefix + "." // "firecracker-ci/<minor>/<arch>/vmlinux-5.10."
	type patch struct {
		n   int
		key string
	}
	var patches []patch
	for _, c := range listing.Contents {
		rest, ok := strings.CutPrefix(c.Key, exact)
		if !ok || strings.Contains(rest, ".") {
			continue // excludes companion files like "...239.config"
		}
		n, err := strconv.Atoi(rest)
		if err != nil {
			continue
		}
		patches = append(patches, patch{n: n, key: c.Key})
	}
	if len(patches) == 0 {
		return "", fmt.Errorf("no kernel build found under %s", listURL)
	}
	sort.Slice(patches, func(i, j int) bool { return patches[i].n < patches[j].n })
	best := patches[len(patches)-1].key
	return fmt.Sprintf("%s/%s", kernelBucketURL, best), nil
}

func (e *Env) stageFirecrackerAssetsToRustfs(ctx context.Context, bucket string, digests map[string]map[string]string) error {
	ns := e.Namespace()
	timeout := e.Cfg.WaitTimeout(MicroVMStageTimeout)
	log.Infof(">> Waiting for rustfs in namespace %s...", ns)
	if err := e.Kube.RolloutStatus(ctx, kube.KindDeployment, ns, "rustfs", timeout); err != nil {
		return err
	}
	if err := e.Kube.WaitJobComplete(ctx, ns, "rustfs-bucket-init", timeout); err != nil {
		return err
	}

	node, err := e.rustfsNodeName(ctx, ns)
	if err != nil {
		return err
	}
	svc, err := e.Kube.Typed.CoreV1().Services(ns).Get(ctx, "rustfs", metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("while getting service %s/rustfs: %w", ns, err)
	}
	if svc.Spec.ClusterIP == "" || svc.Spec.ClusterIP == corev1.ClusterIPNone {
		return fmt.Errorf("service %s/rustfs has no ClusterIP", ns)
	}
	endpoint := "http://" + net.JoinHostPort(svc.Spec.ClusterIP, "9000")

	awsCLIArgs := func(args ...string) []string {
		return append([]string{
			"run", "--rm", "-i",
			"--network", "container:" + node,
			"-e", "AWS_ACCESS_KEY_ID=rustfsadmin",
			"-e", "AWS_SECRET_ACCESS_KEY=rustfsadmin",
			"-e", "AWS_REGION=us-east-1",
			"-e", "AWS_ENDPOINT_URL=" + endpoint,
			rustfsAWSCLIImage,
		}, args...)
	}
	awsCLI := func(stdin io.Reader, args ...string) error {
		return e.runCmd(ctx, stdin, "docker", awsCLIArgs(args...)...)
	}

	if bucket != defaultKindMicroVMBucket {
		if _, err := e.runCmdOutput(ctx, "docker", awsCLIArgs("s3api", "head-bucket", "--bucket", bucket)...); err != nil {
			if err := awsCLI(nil, "s3api", "create-bucket", "--bucket", bucket); err != nil {
				return fmt.Errorf("while creating bucket %s in rustfs: %w", bucket, err)
			}
		}
	}

	prefixURL := fmt.Sprintf("s3://%s/%s/", bucket, firecrackerAssetsPrefix)
	lsOut, _ := e.runCmdOutput(ctx, "docker", awsCLIArgs("s3", "ls", "--recursive", prefixURL)...)
	existing := fieldsSet(lsOut)

	log.Infof(">> Uploading assets to %s via %s (netns of %s)...", prefixURL, endpoint, node)
	for _, arch := range e.firecrackerArches() {
		outDir := e.Cfg.Path("bin", firecrackerAssetsPrefix, arch)
		for _, f := range firecrackerAssets {
			sha := digests[arch][f]
			key := fmt.Sprintf("%s/%s/%s", firecrackerAssetsPrefix, arch, sha)
			if existing[key] {
				log.Infof("   %s/%s (%s) already in s3://%s; skipping.", arch, f, sha, bucket)
				continue
			}
			log.Infof("   %s/%s -> %s", arch, f, key)
			file, err := os.Open(filepath.Join(outDir, f))
			if err != nil {
				return err
			}
			dst := fmt.Sprintf("s3://%s/%s", bucket, key)
			err = awsCLI(file, "s3", "cp", "-", dst)
			_ = file.Close()
			if err != nil {
				return fmt.Errorf("while uploading %s/%s to rustfs: %w", arch, f, err)
			}
		}
	}

	log.Infof(">> Done. Verify:")
	return awsCLI(nil, "s3", "ls", "--recursive", prefixURL)
}

func (e *Env) stageFirecrackerAssetsToGCS(ctx context.Context, bucket string, digests map[string]map[string]string) error {
	var projectFlag []string
	if e.Cfg.ProjectID != "" {
		projectFlag = []string{"--project=" + e.Cfg.ProjectID}
	}

	prefixURL := fmt.Sprintf("gs://%s/%s/", bucket, firecrackerAssetsPrefix)
	lsArgs := append(append([]string{"storage", "ls", "--recursive"}, projectFlag...), prefixURL)
	lsOut, _ := e.runCmdOutput(ctx, "gcloud", lsArgs...)
	existing := fieldsSet(lsOut)

	for _, arch := range e.firecrackerArches() {
		outDir := e.Cfg.Path("bin", firecrackerAssetsPrefix, arch)
		for _, f := range firecrackerAssets {
			sha := digests[arch][f]
			dst := fmt.Sprintf("gs://%s/%s/%s/%s", bucket, firecrackerAssetsPrefix, arch, sha)
			if existing[dst] {
				log.Infof("   %s/%s (%s) already in gs://%s; skipping.", arch, f, sha, bucket)
				continue
			}
			log.Infof("   %s/%s -> %s", arch, f, dst)
			args := append(append([]string{"storage", "cp"}, projectFlag...), filepath.Join(outDir, f), dst)
			if err := e.runCmd(ctx, nil, "gcloud", args...); err != nil {
				return fmt.Errorf("while uploading %s/%s to GCS: %w", arch, f, err)
			}
		}
	}

	log.Infof(">> Done. Verify:")
	return e.runCmd(ctx, nil, "gcloud", lsArgs...)
}
