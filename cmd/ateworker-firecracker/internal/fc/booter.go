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

import "context"

// pmemDeviceID and driveDeviceID name the two devices Boot configures: the
// shared, read-only golden rootfs on pmem, and the one per-container
// writable layer on a block device.
const (
	pmemDeviceID  = "rootfs"
	driveDeviceID = "container0"
)

// Booter holds one actor's boot-time configuration and drives a firecracker
// instance through its configuration calls in sequence, then starts it.
// All paths (kernelPath, rootfsPath, drivePath, udsPath) are as firecracker
// itself will see them, not host paths: the caller places the backing
// files inside the jailer's chroot and resolves the chroot-relative names
// before constructing a Booter.
type Booter struct {
	client     *Client
	kernelPath string
	rootfsPath string
	drivePath  string
	udsPath    string
	vcpuCount  int64
	memSizeMiB int64
}

// NewBooter returns a Booter for one actor's cold boot. udsPath is the
// chroot-relative name firecracker will listen on for host-initiated vsock
// connections; the caller dials it (at the chroot-prefixed path) once Boot
// returns, to reach fc-agent.
func NewBooter(client *Client, kernelPath, rootfsPath, drivePath, udsPath string, vcpuCount, memSizeMiB int64) *Booter {
	return &Booter{
		client:     client,
		kernelPath: kernelPath,
		rootfsPath: rootfsPath,
		drivePath:  drivePath,
		udsPath:    udsPath,
		vcpuCount:  vcpuCount,
		memSizeMiB: memSizeMiB,
	}
}

// Boot configures and starts the VM: boot source, entropy, the golden
// rootfs on pmem, the per-container writable drive, vsock, machine config,
// then InstanceStart.
func (b *Booter) Boot(ctx context.Context) error {
	if err := b.client.PutGuestBootSource(ctx, b.kernelPath); err != nil {
		return err
	}
	if err := b.client.PutGuestEntropyDevice(ctx); err != nil {
		return err
	}
	if err := b.client.PutGuestPmem(ctx, pmemDeviceID, b.rootfsPath, true /* root device */, true /* read-only */); err != nil {
		return err
	}
	if err := b.client.PutGuestDrive(ctx, driveDeviceID, b.drivePath, false, false); err != nil {
		return err
	}
	if err := b.client.PutGuestVsock(ctx, b.udsPath); err != nil {
		return err
	}
	if err := b.client.PutMachineConfig(ctx, b.vcpuCount, b.memSizeMiB); err != nil {
		return err
	}
	return b.client.CreateSyncAction(ctx)
}
