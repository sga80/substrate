// Copyright 2026 The Agent Substrate Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package steps

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	atev1 "go.ate.dev/substrate/api/infra/k8s/ate/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"go.ate.dev/substrate/cmd/ate-setup/internal/config"
	"go.ate.dev/substrate/cmd/ate-setup/internal/kube"
	"go.ate.dev/substrate/cmd/ate-setup/internal/render"
)

func TestFirecrackerArches(t *testing.T) {
	kindEnv := &Env{Cfg: &config.Config{Kind: true}}
	if got, want := kindEnv.firecrackerArches(), []string{runtime.GOARCH}; !reflect.DeepEqual(got, want) {
		t.Errorf("Kind firecrackerArches() = %v, want %v", got, want)
	}
	nonKindEnv := &Env{Cfg: &config.Config{Kind: false}}
	if got, want := nonKindEnv.firecrackerArches(), firecrackerSupportedArches; !reflect.DeepEqual(got, want) {
		t.Errorf("non-Kind firecrackerArches() = %v, want %v", got, want)
	}
}

func testFirecrackerAssetDigests() map[string]string {
	return map[string]string{
		"firecracker": sha256HexString("fc-bytes"),
		"vmlinux":     sha256HexString("vmlinux-bytes"),
	}
}

func writeValidFirecrackerAssets(t *testing.T, dir string) {
	t.Helper()
	for name, body := range map[string]string{
		"firecracker": "fc-bytes",
		"vmlinux":     "vmlinux-bytes",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestVerifyFirecrackerAssetDigests(t *testing.T) {
	digests := testFirecrackerAssetDigests()

	t.Run("matching digests succeed", func(t *testing.T) {
		dir := t.TempDir()
		writeValidFirecrackerAssets(t, dir)
		if err := verifyFirecrackerAssetDigests(dir, digests); err != nil {
			t.Fatalf("verifyFirecrackerAssetDigests() = %v, want nil", err)
		}
	})

	t.Run("mismatched digests report all mismatches at once", func(t *testing.T) {
		dir := t.TempDir()
		writeValidFirecrackerAssets(t, dir)
		if err := os.WriteFile(filepath.Join(dir, "vmlinux"), []byte("bad-kernel"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "firecracker"), []byte("bad-fc"), 0o644); err != nil {
			t.Fatal(err)
		}
		err := verifyFirecrackerAssetDigests(dir, digests)
		if err == nil {
			t.Fatal("verifyFirecrackerAssetDigests() = nil, want mismatch error")
		}
		for _, wantSubstr := range []string{
			"vmlinux: got " + sha256HexString("bad-kernel") + ", want " + digests["vmlinux"],
			"firecracker: got " + sha256HexString("bad-fc") + ", want " + digests["firecracker"],
		} {
			if !strings.Contains(err.Error(), wantSubstr) {
				t.Errorf("verifyFirecrackerAssetDigests() = %q, missing %q", err, wantSubstr)
			}
		}
	})

	t.Run("missing file fails", func(t *testing.T) {
		dir := t.TempDir()
		writeValidFirecrackerAssets(t, dir)
		if err := os.Remove(filepath.Join(dir, "vmlinux")); err != nil {
			t.Fatal(err)
		}
		if err := verifyFirecrackerAssetDigests(dir, digests); err == nil {
			t.Fatal("verifyFirecrackerAssetDigests() succeeded with missing file, want error")
		}
	})

	t.Run("empty digests map fails", func(t *testing.T) {
		if err := verifyFirecrackerAssetDigests(t.TempDir(), nil); err == nil {
			t.Fatal("verifyFirecrackerAssetDigests() succeeded with nil digests, want error")
		}
	})
}

func TestFirecrackerAssetsNeedAssemble(t *testing.T) {
	stamp := firecrackerAssetStamp("amd64", defaultFirecrackerVersion)
	const wantStamp = "arch=amd64\nfirecracker=v1.14.4\n"
	if stamp != wantStamp {
		t.Fatalf("firecrackerAssetStamp() =\n%q\nwant\n%q", stamp, wantStamp)
	}
	digests := testFirecrackerAssetDigests()

	t.Run("missing file triggers assemble without stale warning", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "firecracker"), []byte("firecracker"), 0o644); err != nil {
			t.Fatal(err)
		}
		need, stale, err := firecrackerAssetsNeedAssemble(dir, stamp, digests)
		if err != nil || !need || stale {
			t.Errorf("firecrackerAssetsNeedAssemble() = (%v, %v, %v), want (true, false, nil)", need, stale, err)
		}
	})

	t.Run("missing stamp with all files present reports stale", func(t *testing.T) {
		dir := t.TempDir()
		writeValidFirecrackerAssets(t, dir)
		need, stale, err := firecrackerAssetsNeedAssemble(dir, stamp, digests)
		if err != nil || !need || !stale {
			t.Errorf("firecrackerAssetsNeedAssemble() = (%v, %v, %v), want (true, true, nil)", need, stale, err)
		}
	})

	t.Run("mismatched stamp reports stale", func(t *testing.T) {
		dir := t.TempDir()
		writeValidFirecrackerAssets(t, dir)
		oldStamp := firecrackerAssetStamp("amd64", "v1.0.0")
		if err := os.WriteFile(filepath.Join(dir, firecrackerAssetStampFile), []byte(oldStamp), 0o644); err != nil {
			t.Fatal(err)
		}
		need, stale, err := firecrackerAssetsNeedAssemble(dir, stamp, digests)
		if err != nil || !need || !stale {
			t.Errorf("firecrackerAssetsNeedAssemble() = (%v, %v, %v), want (true, true, nil)", need, stale, err)
		}
	})

	t.Run("matching stamp with mismatched file digest returns digest error", func(t *testing.T) {
		dir := t.TempDir()
		writeValidFirecrackerAssets(t, dir)
		if err := os.WriteFile(filepath.Join(dir, firecrackerAssetStampFile), []byte(stamp), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "vmlinux"), []byte("corrupted"), 0o644); err != nil {
			t.Fatal(err)
		}
		need, stale, err := firecrackerAssetsNeedAssemble(dir, stamp, digests)
		wantSubstr := "vmlinux: got " + sha256HexString("corrupted") + ", want " + digests["vmlinux"]
		if err == nil || !strings.Contains(err.Error(), wantSubstr) {
			t.Fatalf("firecrackerAssetsNeedAssemble() err = %v, want substring %q", err, wantSubstr)
		}
		if need || stale {
			t.Errorf("firecrackerAssetsNeedAssemble() = (%v, %v, %v), want (false, false, err)", need, stale, err)
		}
	})

	t.Run("matching stamp and matching digests skip assemble", func(t *testing.T) {
		dir := t.TempDir()
		writeValidFirecrackerAssets(t, dir)
		if err := os.WriteFile(filepath.Join(dir, firecrackerAssetStampFile), []byte(stamp), 0o644); err != nil {
			t.Fatal(err)
		}
		need, stale, err := firecrackerAssetsNeedAssemble(dir, stamp, digests)
		if err != nil || need || stale {
			t.Errorf("firecrackerAssetsNeedAssemble() = (%v, %v, %v), want (false, false, nil)", need, stale, err)
		}
	})
}

// buildFirecrackerTarGz builds a gzipped tar containing one regular file at
// release-<version>-<fcArch>/firecracker-<version>-<fcArch>, matching the
// real GitHub release archive's layout.
func buildFirecrackerTarGz(t *testing.T, version, fcArch, body string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	name := "release-" + version + "-" + fcArch + "/firecracker-" + version + "-" + fcArch
	if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Size: int64(len(body)), Mode: 0o755}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// serveFakeFirecrackerAssets serves a release tarball at the GitHub-shaped
// path assembleFirecrackerAssets requests, and a minimal S3-shaped
// list-objects-v2 response plus the kernel object itself, at whatever base
// URL the caller points resolveFirecrackerKernelURL at. Both can be the same
// server: the two code paths never collide on path or query.
func serveFakeFirecrackerAssets(t *testing.T, version, fcArch string, archive []byte, kernelBody string, failFC bool) string {
	t.Helper()
	kernelKey := "firecracker-ci/v1.13/" + fcArch + "/vmlinux-5.10.239"
	listBody := `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
<Contents><Key>` + kernelKey + `</Key></Contents>
<Contents><Key>` + kernelKey + `.config</Key></Contents>
</ListBucketResult>`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/firecracker-microvm/firecracker/releases/download/"+version+"/firecracker-"+version+"-"+fcArch+".tgz":
			if failFC {
				w.Header().Set("Content-Length", "100")
				_, _ = w.Write([]byte("partial"))
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				panic(http.ErrAbortHandler)
			}
			_, _ = w.Write(archive)
		case r.URL.Path == "/" && r.URL.Query().Get("list-type") == "2":
			_, _ = w.Write([]byte(listBody))
		case r.URL.Path == "/"+kernelKey:
			_, _ = w.Write([]byte(kernelBody))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestAssembleFirecrackerAssets(t *testing.T) {
	silenceStepLog(t)

	const fcBody = "fake-firecracker-binary"
	const kernelBody = "fake-kernel-bytes"
	digests := map[string]string{
		"firecracker": sha256HexString(fcBody),
		"vmlinux":     sha256HexString(kernelBody),
	}

	baseURL := serveFakeFirecrackerAssets(t, "v1.13.1", "x86_64", buildFirecrackerTarGz(t, "v1.13.1", "x86_64", fcBody), kernelBody, false)

	outDir := t.TempDir()
	if err := assembleFirecrackerAssets(t.Context(), baseURL, baseURL, outDir, "amd64", "v1.13.1", digests); err != nil {
		t.Fatalf("assembleFirecrackerAssets() = %v", err)
	}

	for name, wantBody := range map[string]string{
		"firecracker": fcBody,
		"vmlinux":     kernelBody,
	} {
		got, err := os.ReadFile(filepath.Join(outDir, name))
		if err != nil {
			t.Fatalf("reading %s: %v", name, err)
		}
		if string(got) != wantBody {
			t.Errorf("%s content = %q, want %q", name, got, wantBody)
		}
	}

	fi, err := os.Stat(filepath.Join(outDir, "firecracker"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0o111 == 0 {
		t.Errorf("firecracker mode = %v, want executable bit set", fi.Mode())
	}

	stamp, err := os.ReadFile(filepath.Join(outDir, firecrackerAssetStampFile))
	if err != nil {
		t.Fatalf("reading %s: %v", firecrackerAssetStampFile, err)
	}
	if want := firecrackerAssetStamp("amd64", "v1.13.1"); string(stamp) != want {
		t.Errorf("stamp = %q, want %q", stamp, want)
	}
}

func TestAssembleFirecrackerAssetsClearsStampOnFailure(t *testing.T) {
	silenceStepLog(t)

	baseURL := serveFakeFirecrackerAssets(t, "v1.13.1", "x86_64", nil, "", true)

	outDir := t.TempDir()
	stampPath := filepath.Join(outDir, firecrackerAssetStampFile)
	if err := os.WriteFile(stampPath, []byte("pre-existing-stamp\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := assembleFirecrackerAssets(t.Context(), baseURL, baseURL, outDir, "amd64", "v1.13.1", testFirecrackerAssetDigests()); err == nil {
		t.Fatal("assembleFirecrackerAssets() succeeded when the firecracker download aborted mid-stream")
	}
	if _, err := os.Stat(stampPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stamp file after failed assemble: err = %v, want ErrNotExist", err)
	}
	if _, err := os.Stat(filepath.Join(outDir, "firecracker")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("partial firecracker binary after aborted download: err = %v, want ErrNotExist", err)
	}
}

func TestAssembleFirecrackerAssetsRejectsDigestMismatchBeforeStamping(t *testing.T) {
	silenceStepLog(t)

	baseURL := serveFakeFirecrackerAssets(t, "v1.13.1", "x86_64", buildFirecrackerTarGz(t, "v1.13.1", "x86_64", "bad-fc-bytes"), "bad-kernel-bytes", false)

	outDir := t.TempDir()
	err := assembleFirecrackerAssets(t.Context(), baseURL, baseURL, outDir, "amd64", "v1.13.1", testFirecrackerAssetDigests())
	if err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("assembleFirecrackerAssets() = %v, want sha256 mismatch error", err)
	}
	if _, statErr := os.Stat(filepath.Join(outDir, firecrackerAssetStampFile)); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("stamp written despite digest mismatch: %v", statErr)
	}
}

func TestResolveFirecrackerKernelURLPicksNewestPatchAndSkipsCompanionFiles(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
<Contents><Key>firecracker-ci/v1.13/x86_64/vmlinux-5.10.202</Key></Contents>
<Contents><Key>firecracker-ci/v1.13/x86_64/vmlinux-5.10.202.config</Key></Contents>
<Contents><Key>firecracker-ci/v1.13/x86_64/vmlinux-5.10.239</Key></Contents>
<Contents><Key>firecracker-ci/v1.13/x86_64/vmlinux-5.10.239.config</Key></Contents>
</ListBucketResult>`))
	}))
	t.Cleanup(srv.Close)

	got, err := resolveFirecrackerKernelURL(t.Context(), srv.URL, "v1.13.1", "x86_64")
	if err != nil {
		t.Fatalf("resolveFirecrackerKernelURL() = %v", err)
	}
	want := srv.URL + "/firecracker-ci/v1.13/x86_64/vmlinux-5.10.239"
	if got != want {
		t.Errorf("resolveFirecrackerKernelURL() = %q, want %q", got, want)
	}
}

func TestResolveFirecrackerKernelURLNoMatchFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></ListBucketResult>`))
	}))
	t.Cleanup(srv.Close)

	if _, err := resolveFirecrackerKernelURL(t.Context(), srv.URL, "v1.13.1", "x86_64"); err == nil {
		t.Fatal("resolveFirecrackerKernelURL() = nil, want an error when no kernel build matches")
	}
}

// TestFirecrackerSandboxConfigTemplate checks loadFirecrackerAssetDigests
// against the real checked-in template, the same way
// TestMicroVMSandboxConfigTemplate checks microVM's: every pinned digest for
// every asset is a real 64-char sha256 hex string, amd64 and arm64 pin
// different digests, and rendering with either bucket scheme leaves no
// unexpanded placeholder and decodes to a single SandboxConfig naming
// "firecracker".
func TestFirecrackerSandboxConfigTemplate(t *testing.T) {
	tmplPath := filepath.Join(repoRoot(t), firecrackerSandboxConfigTemplate)
	digests, err := loadFirecrackerAssetDigests(tmplPath)
	if err != nil {
		t.Fatalf("loadFirecrackerAssetDigests(%s) = %v", tmplPath, err)
	}
	for _, arch := range firecrackerSupportedArches {
		for _, f := range firecrackerAssets {
			d := digests[arch][f]
			if len(d) != 64 {
				t.Errorf("digests[%s][%s] = %q, want 64-char sha256 hex", arch, f, d)
			}
		}
	}
	for _, f := range firecrackerAssets {
		if digests["amd64"][f] == digests["arm64"][f] {
			t.Errorf("amd64 and arm64 share the same %s digest: %s", f, digests["amd64"][f])
		}
	}

	for _, tc := range []struct {
		scheme string
		bucket string
	}{
		{scheme: "gs", bucket: "my-test-bucket"},
		{scheme: "s3", bucket: defaultKindMicroVMBucket},
	} {
		t.Run(tc.scheme, func(t *testing.T) {
			rendered, err := render.Template(tmplPath, map[string]string{
				"BUCKET_SCHEME":     tc.scheme,
				"ASSET_BUCKET_NAME": tc.bucket,
			}, nil)
			if err != nil {
				t.Fatalf("render.Template(%s) = %v", tmplPath, err)
			}
			if strings.Contains(string(rendered), "${") {
				t.Errorf("rendered manifest still contains unexpanded placeholder:\n%s", rendered)
			}
			for _, arch := range firecrackerSupportedArches {
				for _, f := range firecrackerAssets {
					wantDigest := digests[arch][f]
					wantURL := tc.scheme + "://" + tc.bucket + "/" + firecrackerAssetsPrefix + "/" + arch + "/" + wantDigest
					if !strings.Contains(string(rendered), wantURL) {
						t.Errorf("rendered manifest missing expected bucket URL %q:\n%s", wantURL, rendered)
					}
				}
			}
			objs, err := kube.DecodeManifestBytes(rendered)
			if err != nil {
				t.Fatalf("DecodeManifestBytes() = %v", err)
			}
			wantGVK := atev1.GroupVersion.WithKind("SandboxConfig")
			if len(objs) != 1 || objs[0].GroupVersionKind() != wantGVK || objs[0].GetName() != "firecracker" {
				t.Errorf("decoded objects = %v, want single %v/firecracker", objs, wantGVK)
			}
		})
	}
}

// TestPrepareFirecrackerVMDepsRequiresBucketOnNonKind mirrors
// TestPrepareMicroVMDepsRequiresBucketOnNonKind: the shared microVMBucket()
// preflight has to fail, and fail first, before any file, network, or
// cluster access is attempted.
func TestPrepareFirecrackerVMDepsRequiresBucketOnNonKind(t *testing.T) {
	silenceStepLog(t)

	cs := fake.NewClientset()
	env := &Env{
		Cfg:  &config.Config{Root: t.TempDir(), Kind: false},
		Kube: kube.NewFromClients(nil, cs, nil, cs.Discovery()),
	}
	if _, err := env.PrepareFirecrackerVMDeps(t.Context()); err == nil || !strings.Contains(err.Error(), "BUCKET_NAME") {
		t.Fatalf("PrepareFirecrackerVMDeps() on non-Kind without BucketName = %v, want BUCKET_NAME error", err)
	}
	if got := len(cs.Actions()); got != 0 {
		t.Errorf("PrepareFirecrackerVMDeps() made %d API calls before preflight failed, want 0", got)
	}
}

func TestStageFirecrackerAssetsToGCS(t *testing.T) {
	silenceStepLog(t)

	tmplPath := filepath.Join(repoRoot(t), firecrackerSandboxConfigTemplate)
	digests, err := loadFirecrackerAssetDigests(tmplPath)
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	binDir := t.TempDir()
	callsFile := filepath.Join(t.TempDir(), "gcloud-calls.txt")
	existingObj := "gs://test-bucket-assets/" + firecrackerAssetsPrefix + "/amd64/" + digests["amd64"]["vmlinux"]
	script := "#!/bin/sh\necho \"$*\" >> " + callsFile + "\nif [ \"$2\" = \"ls\" ]; then\n  echo \"" + existingObj + "\"\nfi\n"
	if err := os.WriteFile(filepath.Join(binDir, "gcloud"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	for _, arch := range firecrackerSupportedArches {
		dir := filepath.Join(root, "bin", firecrackerAssetsPrefix, arch)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, f := range firecrackerAssets {
			if err := os.WriteFile(filepath.Join(dir, f), []byte(f), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	env := &Env{Cfg: &config.Config{Root: root, BucketName: "test-bucket"}}
	if err := env.stageFirecrackerAssetsToGCS(t.Context(), "test-bucket-assets", digests); err != nil {
		t.Fatalf("stageFirecrackerAssetsToGCS() = %v", err)
	}

	gotBytes, err := os.ReadFile(callsFile)
	if err != nil {
		t.Fatal(err)
	}
	got := string(gotBytes)
	for _, arch := range firecrackerSupportedArches {
		for _, f := range firecrackerAssets {
			src := filepath.Join(root, "bin", firecrackerAssetsPrefix, arch, f)
			dst := "gs://test-bucket-assets/" + firecrackerAssetsPrefix + "/" + arch + "/" + digests[arch][f]
			want := "storage cp " + src + " " + dst
			if dst == existingObj {
				if strings.Contains(got, want) {
					t.Errorf("expected existing object %q to be skipped, but found %q in:\n%s", dst, want, got)
				}
				continue
			}
			if !strings.Contains(got, want) {
				t.Errorf("missing expected gcloud upload %q in:\n%s", want, got)
			}
		}
	}
}

func TestStageFirecrackerAssetsToRustfs(t *testing.T) {
	silenceStepLog(t)

	tmplPath := filepath.Join(repoRoot(t), firecrackerSandboxConfigTemplate)
	digests, err := loadFirecrackerAssetDigests(tmplPath)
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	binDir := t.TempDir()
	callsFile := filepath.Join(t.TempDir(), "docker-calls.txt")
	existingKey := firecrackerAssetsPrefix + "/" + runtime.GOARCH + "/" + digests[runtime.GOARCH]["vmlinux"]
	script := "#!/bin/sh\necho \"$*\" >> " + callsFile + "\ncase \"$*\" in\n  *\"s3 ls --recursive\"*)\n    echo \"2026-10-28 00:00:00 123 " + existingKey + "\"\n    ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	archDir := filepath.Join(root, "bin", firecrackerAssetsPrefix, runtime.GOARCH)
	if err := os.MkdirAll(archDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range firecrackerAssets {
		if err := os.WriteFile(filepath.Join(archDir, f), []byte(f), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	replicas := int32(1)
	cs := fake.NewClientset(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "kind-worker"}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "kind-worker2"}},
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "rustfs", Namespace: "ate-system", Generation: 1},
			Spec:       appsv1.DeploymentSpec{Replicas: &replicas},
			Status: appsv1.DeploymentStatus{
				ObservedGeneration: 1,
				Replicas:           1,
				UpdatedReplicas:    1,
				ReadyReplicas:      1,
				AvailableReplicas:  1,
			},
		},
		&batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: "rustfs-bucket-init", Namespace: "ate-system"},
			Status: batchv1.JobStatus{
				Conditions: []batchv1.JobCondition{{
					Type:   batchv1.JobComplete,
					Status: corev1.ConditionTrue,
				}},
			},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "rustfs-old-failed",
				Namespace: "ate-system",
				Labels:    map[string]string{"app": "rustfs"},
			},
			Spec:   corev1.PodSpec{NodeName: "kind-worker"},
			Status: corev1.PodStatus{Phase: corev1.PodFailed},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "rustfs-abc",
				Namespace: "ate-system",
				Labels:    map[string]string{"app": "rustfs"},
			},
			Spec: corev1.PodSpec{NodeName: "kind-worker2"},
		},
		&corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "rustfs", Namespace: "ate-system"},
			Spec:       corev1.ServiceSpec{ClusterIP: "fd00:10:96::1234"},
		},
	)

	env := &Env{
		Cfg:  &config.Config{Root: root, Kind: true},
		Kube: kube.NewFromClients(nil, cs, nil, cs.Discovery()),
	}
	if err := env.stageFirecrackerAssetsToRustfs(t.Context(), defaultKindMicroVMBucket, digests); err != nil {
		t.Fatalf("stageFirecrackerAssetsToRustfs() = %v", err)
	}

	gotBytes, err := os.ReadFile(callsFile)
	if err != nil {
		t.Fatal(err)
	}
	got := string(gotBytes)
	if !strings.Contains(got, "--network container:kind-worker2") {
		t.Errorf("expected rustfs pod's node (kind-worker2) in docker args, got:\n%s", got)
	}
	if !strings.Contains(got, "AWS_ENDPOINT_URL=http://[fd00:10:96::1234]:9000") {
		t.Errorf("expected bracketed IPv6 endpoint URL in docker args, got:\n%s", got)
	}
	for _, f := range firecrackerAssets {
		key := firecrackerAssetsPrefix + "/" + runtime.GOARCH + "/" + digests[runtime.GOARCH][f]
		want := "s3 cp - s3://" + defaultKindMicroVMBucket + "/" + key
		if key == existingKey {
			if strings.Contains(got, want) {
				t.Errorf("expected existing object %q to be skipped, but found %q in:\n%s", key, want, got)
			}
			continue
		}
		if !strings.Contains(got, want) {
			t.Errorf("missing expected rustfs upload %q in:\n%s", want, got)
		}
	}
}

// TestFirecrackerDepsStepsAreSeparableFromContext mirrors
// TestMicroVMDepsStepsAreSeparableFromContext: a cancelled context fails
// immediately rather than running any step.
func TestFirecrackerDepsStepsAreSeparableFromContext(t *testing.T) {
	silenceStepLog(t)

	env := &Env{Cfg: &config.Config{Root: t.TempDir(), Kind: true}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := env.PrepareFirecrackerVMDeps(ctx); err == nil {
		t.Error("PrepareFirecrackerVMDeps() with a cancelled context = nil, want an error")
	}
	if err := env.applyFirecrackerSandboxConfig(ctx, &FirecrackerPrepared{}); err == nil {
		t.Error("applyFirecrackerSandboxConfig() with a cancelled context = nil, want an error")
	}
}
