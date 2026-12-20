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
	"fmt"
)

// bootArgs is the kernel command line.
//
//	console=ttyS0 - use the ttyS0 serial port for boot console output, the
//	                only one firecracker provides.
//	reboot=k      - use the keyboard controller mechanism on reboot.
//	panic=1       - restart a second after a kernel panic.
//	pci=off       - don't look for a pci bus; firecracker doesn't provide one.
//	init=/init    - the kernel's default init search (/sbin/init, /etc/init,
//	                /bin/init, /bin/sh) never tries plain /init on a direct
//	                rootfs boot (no initramfs); without this the kernel finds
//	                nothing and panics ("No working init found").
const bootArgs = "console=ttyS0 reboot=k panic=1 pci=off init=/init"

// BootSource is the body of PUT /boot-source.
type BootSource struct {
	KernelImagePath string `json:"kernel_image_path"`
	BootArgs        string `json:"boot_args"`
}

// PutGuestBootSource sets the guest kernel image and boot args via
// PUT /boot-source.
func (c *Client) PutGuestBootSource(ctx context.Context, kernelImagePath string) error {
	body := BootSource{
		KernelImagePath: kernelImagePath,
		BootArgs:        bootArgs,
	}
	if err := c.api.put(ctx, "/boot-source", body); err != nil {
		return fmt.Errorf("put guest boot source: %w", err)
	}
	return nil
}

// Drive is the body of PUT /drives/{id}. The shared, read-only rootfs base
// layer lives on pmem instead (see Pmem below); a Drive is the
// per-container writable layer, one block device per container.
type Drive struct {
	DriveID      string `json:"drive_id"`
	PathOnHost   string `json:"path_on_host"`
	IsRootDevice bool   `json:"is_root_device"`
	IsReadOnly   bool   `json:"is_read_only"`
}

// PutGuestDrive attaches a block device via PUT /drives/{id}.
func (c *Client) PutGuestDrive(ctx context.Context, id, pathOnHost string, isRootDevice, isReadOnly bool) error {
	body := Drive{
		DriveID:      id,
		PathOnHost:   pathOnHost,
		IsRootDevice: isRootDevice,
		IsReadOnly:   isReadOnly,
	}
	if err := c.api.put(ctx, "/drives/"+id, body); err != nil {
		return fmt.Errorf("put guest drive %q: %w", id, err)
	}
	return nil
}

// Pmem is the body of PUT /pmem/{id}. This is the base/golden rootfs
// layer: a virtio-pmem device maps the backing file's host page cache
// directly into guest address space (DAX), shared read-only across every
// VM booted from the same file, which is what the per-container block
// drives above cannot give us.
type Pmem struct {
	ID         string `json:"id"`
	PathOnHost string `json:"path_on_host"`
	RootDevice bool   `json:"root_device,omitempty"`
	ReadOnly   bool   `json:"read_only,omitempty"`
}

// PutGuestPmem attaches a virtio-pmem device via PUT /pmem/{id}.
func (c *Client) PutGuestPmem(ctx context.Context, id, pathOnHost string, rootDevice, readOnly bool) error {
	body := Pmem{
		ID:         id,
		PathOnHost: pathOnHost,
		RootDevice: rootDevice,
		ReadOnly:   readOnly,
	}
	if err := c.api.put(ctx, "/pmem/"+id, body); err != nil {
		return fmt.Errorf("put guest pmem %q: %w", id, err)
	}
	return nil
}

// EntropyDevice is the body of PUT /entropy. No fields are required: this
// just seeds the guest's crng from host randomness.
type EntropyDevice struct{}

// PutGuestEntropyDevice enables the guest's entropy device via PUT /entropy.
func (c *Client) PutGuestEntropyDevice(ctx context.Context) error {
	if err := c.api.put(ctx, "/entropy", EntropyDevice{}); err != nil {
		return fmt.Errorf("put guest entropy device: %w", err)
	}
	return nil
}

// GuestCID is the guest-side vsock CID. Firecracker requires >= 3; the
// value itself doesn't matter since there is one guest per VM, each with
// its own host-side uds_path.
const GuestCID = 5

// Vsock is the body of PUT /vsock.
type Vsock struct {
	GuestCID uint32 `json:"guest_cid"`
	UDSPath  string `json:"uds_path"`
}

// PutGuestVsock configures the vsock device via PUT /vsock. udsPath is the
// host-side unix socket firecracker listens on for host-initiated
// connections to fc-agent.
func (c *Client) PutGuestVsock(ctx context.Context, udsPath string) error {
	body := Vsock{
		GuestCID: GuestCID,
		UDSPath:  udsPath,
	}
	if err := c.api.put(ctx, "/vsock", body); err != nil {
		return fmt.Errorf("put guest vsock: %w", err)
	}
	return nil
}

// MachineConfiguration is the body of PUT /machine-config.
type MachineConfiguration struct {
	VCPUCount  int64 `json:"vcpu_count"`
	MemSizeMiB int64 `json:"mem_size_mib"`
	// TrackDirtyPages enables incremental (diff) snapshots: a diff snapshot
	// carries only the memory dirtied since a previous snapshot, instead of
	// a full copy of guest memory every time.
	TrackDirtyPages bool `json:"track_dirty_pages"`
}

// PutMachineConfig sets the vCPU count and memory size via
// PUT /machine-config. Sizing (converting an actor's declared limits to a
// vCPU count and MiB) is the caller's job, the same way
// cmd/ateworker-microvm/run.go resolves it before calling CreateVM.
func (c *Client) PutMachineConfig(ctx context.Context, vcpuCount, memSizeMiB int64) error {
	body := MachineConfiguration{
		VCPUCount:       vcpuCount,
		MemSizeMiB:      memSizeMiB,
		TrackDirtyPages: true,
	}
	if err := c.api.put(ctx, "/machine-config", body); err != nil {
		return fmt.Errorf("put machine config: %w", err)
	}
	return nil
}

// instanceStartActionType boots a fully configured, not-yet-started VM.
const instanceStartActionType = "InstanceStart"

// InstanceActionInfo is the body of PUT /actions.
type InstanceActionInfo struct {
	ActionType string `json:"action_type"`
}

// CreateSyncAction boots the configured VM via PUT /actions
// (action_type=InstanceStart).
func (c *Client) CreateSyncAction(ctx context.Context) error {
	body := InstanceActionInfo{ActionType: instanceStartActionType}
	if err := c.api.put(ctx, "/actions", body); err != nil {
		return fmt.Errorf("create sync action %q: %w", instanceStartActionType, err)
	}
	return nil
}

// SnapshotCreateParams is the body of PUT /snapshot/create.
type SnapshotCreateParams struct {
	MemFilePath  string `json:"mem_file_path"`
	SnapshotPath string `json:"snapshot_path"`
}

// CreateSnapshot pauses and snapshots the running VM via
// PUT /snapshot/create: memFilePath gets the guest memory, snapshotPath
// gets the microVM state. The caller pauses the VM first if it isn't
// already (firecracker requires a paused VM to snapshot).
func (c *Client) CreateSnapshot(ctx context.Context, memFilePath, snapshotPath string) error {
	body := SnapshotCreateParams{
		MemFilePath:  memFilePath,
		SnapshotPath: snapshotPath,
	}
	if err := c.api.put(ctx, "/snapshot/create", body); err != nil {
		return fmt.Errorf("create snapshot: %w", err)
	}
	return nil
}

// memoryBackend is the body of SnapshotLoadParams.mem_backend. Load uses
// this instead of the deprecated top-level mem_file_path.
type memoryBackend struct {
	BackendType string `json:"backend_type"`
	BackendPath string `json:"backend_path"`
}

// SnapshotLoadParams is the body of PUT /snapshot/load.
type SnapshotLoadParams struct {
	SnapshotPath string        `json:"snapshot_path"`
	MemBackend   memoryBackend `json:"mem_backend"`
	ResumeVM     bool          `json:"resume_vm"`
}

// LoadSnapshot relaunches a VM from a snapshot via PUT /snapshot/load.
// resumeVM, when true, resumes the VM immediately on a successful load;
// when false the VM stays paused until a separate resume.
//
// TODO: switch BackendType to "Uffd" once a userfaultfd handler process
// exists. File reads the whole memory snapshot into RAM before the guest
// resumes, so restore latency scales with snapshot size and every restored
// VM is fully resident even if it stays idle. Uffd resumes the guest
// immediately and pages memory in only as touched — the mechanism behind
// sub-second snapshot-restore cold starts — at the cost of a per-page fault
// on first touch and a new process that must stay up or guest memory
// accesses stall.
func (c *Client) LoadSnapshot(ctx context.Context, snapshotPath, memFilePath string, resumeVM bool) error {
	body := SnapshotLoadParams{
		SnapshotPath: snapshotPath,
		MemBackend: memoryBackend{
			BackendType: "File",
			BackendPath: memFilePath,
		},
		ResumeVM: resumeVM,
	}
	if err := c.api.put(ctx, "/snapshot/load", body); err != nil {
		return fmt.Errorf("load snapshot: %w", err)
	}
	return nil
}
