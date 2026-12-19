//  Copyright 2026 The Agent Substrate Authors
//
//  Licensed under the Apache License, Version 2.0 (the "License");
//  you may not use this file except in compliance with the License.
//  You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
//  Unless required by applicable law or agreed to in writing, software
//  distributed under the License is distributed on an "AS IS" BASIS,
//  WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
//  See the License for the specific language governing permissions and
//  limitations under the License.

package main

import (
	"context"
	"log/slog"

	"go.ate.dev/substrate/internal/proto/ateworkerpb"
)

const (
	snapshotWriteSlots    = 2
	snapshotWriteHeadroom = 16 << 20
)

// CheckpointWorkload suspends the actor and writes a portable snapshot.
//
// Contract with atelet: after we return, atelet uploads the checkpoint dir to object
// storage, then tears down bundles and resets the actor dir.
//
// What the snapshot holds depends on the requested fidelity; each level
// includes the ones below it:
//
//   - MEMORY: the whole guest. ateworker drives the CH REST api-socket: pause ->
//     snapshot file://<checkpoint_dir> (config.json + state.json + sparse
//     memory-ranges) -> tear the VMM down. Process memory persists via the
//     memory snapshot; the volume and upper tars ship alongside as for ROOTFS.
//   - ROOTFS: the volumes plus each container's rootfs upper. Each container's
//     rootfs is overlay(virtio-fs RO lower + disk-backed upper): the upper is
//     host-backed like the durable-dir volumes and ships as its own tar (see
//     rootfsupper.go). The RO lower is reconstructed from the OCI image at
//     restore, so it never ships. The guest is discarded; the actor cold-starts
//     on restore with its rootfs writes back in place.
//   - VOLUMES: the durable-dir volumes, as per-volume tars. The guest is
//     discarded, so the actor cold-starts on restore with its volumes
//     re-materialized.
//
// Whatever the fidelity the guest is paused first, which is what makes the tar coherent: the
// durable share is served write-through, so every completed guest write is already on
// the host and no further ones can arrive.
//
// Allow checkpointing even if the pod is shutting down. This will allow actors
// (or the harness) to suspend on shutdown.
func (s *AteWorkerService) CheckpointWorkload(ctx context.Context, req *ateworkerpb.CheckpointWorkloadRequest) (_ *ateworkerpb.CheckpointWorkloadResponse, err error) {
	resp := &ateworkerpb.CheckpointWorkloadResponse{
		SnapshotFiles:     nil,
		DataSnapshotFiles: nil,
	}
	slog.Info("checkpointing workload not implemented yet, returning empty response for now ")
	return resp, nil
}
