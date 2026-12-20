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

package fc

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeFC is a stand-in firecracker REST server on a unix socket. It records
// the requests it receives so tests can assert on method/path/body, and
// lets a test override the response for a given path.
type fakeFC struct {
	mu        sync.Mutex
	requests  []recordedReq
	responses map[string]fakeResponse
	srv       *http.Server
}

type recordedReq struct {
	method string
	path   string
	body   string
}

type fakeResponse struct {
	status int
	body   string
}

func startFakeFC(t *testing.T) (*Client, *fakeFC) {
	t.Helper()
	sockPath := filepath.Join(t.TempDir(), "fc.sock")
	lis, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}

	f := &fakeFC{responses: map[string]fakeResponse{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.requests = append(f.requests, recordedReq{method: r.Method, path: r.URL.Path, body: string(body)})
		resp, overridden := f.responses[r.URL.Path]
		f.mu.Unlock()

		if overridden {
			if resp.body != "" {
				w.Header().Set("Content-Type", "application/json")
			}
			w.WriteHeader(resp.status)
			_, _ = w.Write([]byte(resp.body))
			return
		}
		if r.URL.Path == "/" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"1","app_name":"firecracker","state":"Not started","vmm_version":"1.14.4"}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	f.srv = &http.Server{Handler: mux}
	go f.srv.Serve(lis)
	t.Cleanup(func() { _ = f.srv.Close() })

	return NewClient(sockPath), f
}

// setResponse makes the fake answer path with status/body instead of its
// default 204.
func (f *fakeFC) setResponse(path string, status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.responses[path] = fakeResponse{status: status, body: body}
}

func (f *fakeFC) recorded() []recordedReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedReq, len(f.requests))
	copy(out, f.requests)
	return out
}

func TestDescribe(t *testing.T) {
	client, _ := startFakeFC(t)
	info, err := client.Describe(context.Background())
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	want := InstanceInfo{ID: "1", AppName: "firecracker", State: "Not started", VMMVersion: "1.14.4"}
	if info != want {
		t.Errorf("Describe = %+v, want %+v", info, want)
	}
}

func TestWaitReadyTimesOut(t *testing.T) {
	client := NewClient(filepath.Join(t.TempDir(), "nonexistent.sock"))
	_, err := client.WaitReady(context.Background(), 50*time.Millisecond)
	if err == nil {
		t.Fatal("WaitReady returned nil for a dead socket, want timeout error")
	}
	if !errors.Is(err, ErrNotReady) {
		t.Errorf("WaitReady error = %v, want it to match ErrNotReady", err)
	}
}

func TestAPIErrorDecodesFaultMessage(t *testing.T) {
	client, fake := startFakeFC(t)
	fake.setResponse("/boot-source", http.StatusBadRequest, `{"fault_message":"kernel image path is invalid"}`)

	err := client.PutGuestBootSource(context.Background(), "vmlinux")
	if err == nil {
		t.Fatal("PutGuestBootSource returned nil, want an error")
	}
	if !strings.Contains(err.Error(), "kernel image path is invalid") {
		t.Errorf("error = %q, want it to contain the decoded fault_message", err.Error())
	}
}

func TestBootSequenceCalls(t *testing.T) {
	client, fake := startFakeFC(t)
	ctx := context.Background()

	if err := client.PutGuestBootSource(ctx, "vmlinux"); err != nil {
		t.Fatalf("PutGuestBootSource: %v", err)
	}
	if err := client.PutGuestEntropyDevice(ctx); err != nil {
		t.Fatalf("PutGuestEntropyDevice: %v", err)
	}
	if err := client.PutGuestPmem(ctx, "rootfs", "firecracker-rootfs.img", true, true); err != nil {
		t.Fatalf("PutGuestPmem: %v", err)
	}
	if err := client.PutGuestDrive(ctx, "container0", "container0.img", false, false); err != nil {
		t.Fatalf("PutGuestDrive: %v", err)
	}
	if err := client.PutGuestVsock(ctx, "vsock.sock"); err != nil {
		t.Fatalf("PutGuestVsock: %v", err)
	}
	if err := client.PutMachineConfig(ctx, 1, 512); err != nil {
		t.Fatalf("PutMachineConfig: %v", err)
	}
	if err := client.CreateSyncAction(ctx); err != nil {
		t.Fatalf("CreateSyncAction: %v", err)
	}
	if err := client.CreateSnapshot(ctx, "mem", "snap"); err != nil {
		t.Fatalf("CreateSnapshot: %v", err)
	}
	if err := client.LoadSnapshot(ctx, "snap", "mem", true); err != nil {
		t.Fatalf("LoadSnapshot: %v", err)
	}

	want := []recordedReq{
		{method: http.MethodPut, path: "/boot-source"},
		{method: http.MethodPut, path: "/entropy"},
		{method: http.MethodPut, path: "/pmem/rootfs"},
		{method: http.MethodPut, path: "/drives/container0"},
		{method: http.MethodPut, path: "/vsock"},
		{method: http.MethodPut, path: "/machine-config"},
		{method: http.MethodPut, path: "/actions"},
		{method: http.MethodPut, path: "/snapshot/create"},
		{method: http.MethodPut, path: "/snapshot/load"},
	}
	got := fake.recorded()
	if len(got) != len(want) {
		t.Fatalf("got %d requests %+v, want %d", len(got), got, len(want))
	}
	for i := range want {
		if got[i].method != want[i].method || got[i].path != want[i].path {
			t.Errorf("request %d = %s %s, want %s %s", i, got[i].method, got[i].path, want[i].method, want[i].path)
		}
	}

	// A handful of bodies are worth checking for real, not just the path:
	// the ones with non-obvious field choices (the pmem root/read-only
	// flags, the kernel boot args, snapshot/load's mem_backend shape).
	var pmem Pmem
	if err := json.Unmarshal([]byte(got[2].body), &pmem); err != nil {
		t.Fatalf("pmem body not JSON: %v (%q)", err, got[2].body)
	}
	if !pmem.RootDevice || !pmem.ReadOnly {
		t.Errorf("pmem body = %+v, want RootDevice and ReadOnly both true", pmem)
	}

	var boot BootSource
	if err := json.Unmarshal([]byte(got[0].body), &boot); err != nil {
		t.Fatalf("boot-source body not JSON: %v (%q)", err, got[0].body)
	}
	if boot.BootArgs != bootArgs {
		t.Errorf("boot args = %q, want %q", boot.BootArgs, bootArgs)
	}

	var load SnapshotLoadParams
	if err := json.Unmarshal([]byte(got[8].body), &load); err != nil {
		t.Fatalf("snapshot/load body not JSON: %v (%q)", err, got[8].body)
	}
	if load.MemBackend.BackendType != "File" || load.MemBackend.BackendPath != "mem" || !load.ResumeVM {
		t.Errorf("snapshot/load body = %+v, want File backend at %q and ResumeVM true", load, "mem")
	}
}

func TestBooterBoot(t *testing.T) {
	client, fake := startFakeFC(t)
	booter := NewBooter(client, "vmlinux", "firecracker-rootfs.img", "container0.img", "vsock.sock", 1, 512)

	if err := booter.Boot(context.Background()); err != nil {
		t.Fatalf("Boot: %v", err)
	}

	want := []string{
		"/boot-source",
		"/entropy",
		"/pmem/" + pmemDeviceID,
		"/drives/" + driveDeviceID,
		"/vsock",
		"/machine-config",
		"/actions",
	}
	got := fake.recorded()
	if len(got) != len(want) {
		t.Fatalf("got %d requests %+v, want %d paths %v", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i].path != want[i] {
			t.Errorf("request %d path = %q, want %q", i, got[i].path, want[i])
		}
	}
}

func TestBooterBootStopsOnFirstError(t *testing.T) {
	client, fake := startFakeFC(t)
	fake.setResponse("/pmem/"+pmemDeviceID, http.StatusBadRequest, `{"fault_message":"bad pmem config"}`)
	booter := NewBooter(client, "vmlinux", "firecracker-rootfs.img", "container0.img", "vsock.sock", 1, 512)

	err := booter.Boot(context.Background())
	if err == nil {
		t.Fatal("Boot returned nil, want the pmem error")
	}

	// boot-source, entropy, then the failing pmem call -- nothing after it.
	got := fake.recorded()
	if len(got) != 3 {
		t.Fatalf("got %d requests %+v, want exactly 3 (stopping at the failing call)", len(got), got)
	}
}
