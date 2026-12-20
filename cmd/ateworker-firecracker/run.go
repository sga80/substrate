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
	"errors"
	"fmt"
	"log/slog"

	"go.ate.dev/substrate/internal/ateworkervalidation"
	"go.ate.dev/substrate/internal/proto/ateletpb"
	"go.ate.dev/substrate/internal/proto/ateworkerpb"
	"go.ate.dev/substrate/internal/resources"
	"go.ate.dev/substrate/internal/sizing"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

// memoryReservedBytes is how much of the worker pod's memory limit we keep from
// actors: the worker process itself, and the page cache of snapshot writes in
// flight.
const memoryReservedBytes = 32<<20 + snapshotWriteSlots*snapshotWriteHeadroom

// coldBootAttempts is how many times a cold boot is tried when the firecracker
// stops before the fc-agent answers. Two: one retry covers a transient guest
// death (a contended host makes the guest's boot pathologically slow, and a
// boot that stalls long enough is torn down guest-side), and beyond that the
// fault is not transient and the caller should hear about it.
const coldBootAttempts = 2

// errFCAgentStopped reports that the Firecracker stopped before the fc-agent
// answered. Callers that can start over (a cold boot has no observable side
// effects until the agent runs the containers) retry on it.
var errFCAgentStopped = errors.New("firecracker stopped before the fc agent answered")

// TODO: compute this number once we implement FC
// actorOverhead is what an actor costs outside its guest, in the same worker
// pod cgroup, which the control plane books with every actor:
var actorOverhead = &ateletpb.RuntimeOverhead{MemoryBytes: 4 << 20, MemoryBytesPerGib: 8 << 20}

// TODO: we need to revisit this for firecracker
// runningActor holds the live state for one actor's micro-VM.
//
//nolint:unused // not constructed yet; scaffolding for the TODO above
type runningActor struct {
	// executionUID identifies this run or restore. Immutable once published.
	executionUID string

	// baseID is the FROZEN base sandbox id propagated across this actor's restore
	// lineage. For a cold-run actor this is the actor's own id; for a restored
	// actor it is the id read from the snapshot's base-id file (the golden id,
	// propagated). CheckpointWorkload writes it back into the next snapshot's
	// base-id file so the chain survives suspend->resume->suspend.
	baseID string
}

// actorBootParams is what a cold boot needs about an actor. It comes from a Run
// request, or from a Restore request whose snapshot fidelity covers only the
// durable-dir volumes (the workload itself cold-starts).
type actorBootParams struct {
	activationUID    string
	actorRef         resources.ActorRef
	actorUID         string
	actorDirs        *ateworkerpb.ActorDirs
	templateAtespace string
	templateName     string
	containers       []*ateworkerpb.Container
	assetPaths       map[string]string
	// egressGateway is nil unless actor TCP should be redirected through atunnel.
	egressGateway *ateworkerpb.EgressGateway
	// size is the actor's declared limits (from the ActorTemplate), supplied on
	// the RunWorkload / RestoreWorkload RPC. It sizes the VM itself (vCPUs,
	// memory); a container's own cgroup limit comes from its declared resources.
	size sizing.SandboxSize
	// rootfsUpperSnapshotDir, when set, names a snapshot directory holding the
	// per-container rootfs upper tars; the cold boot re-materializes the uppers
	// from it instead of starting from a pristine dir. A ROOTFS restore sets it
	// to the restore dir.
	rootfsUpperSnapshotDir string
}

// actorAttribution regroups the actor fields that arrived on the Run/Restore
// request.
func (p actorBootParams) actorAttribution() resources.ActorAttribution {
	return resources.ActorAttribution{
		Ref:              p.actorRef,
		UID:              p.actorUID,
		TemplateAtespace: p.templateAtespace,
		TemplateName:     p.templateName,
	}
}

// RunWorkload boots the actor as a Firecracker micro-VM and starts its containers.
func (s *AteWorkerService) RunWorkload(ctx context.Context, req *ateworkerpb.RunWorkloadRequest) (resp *ateworkerpb.RunWorkloadResponse, retErr error) {
	slog.Info("Starting workload, received request ", slog.Any("req", req))
	if err := ateworkervalidation.ValidateRunWorkloadRequest(ctx, req); err != nil {
		return nil, err
	}
	epoch, err := s.epoch.Require()
	if err != nil {
		return nil, err
	}
	if err := validateRuntimeAssetPaths(req.GetActorUid(), req.GetActorDirs(), req.GetRuntimeAssetPaths()); err != nil {
		return nil, err
	}
	if !s.locks.Lock(ctx, req.GetActorUid()) {
		return nil, fmt.Errorf("gave up waiting for the actor's lock: %w", ctx.Err())
	}
	defer s.locks.Unlock(req.GetActorUid())
	release, err := s.beginRPC(req.GetActorUid(), rpcRunWorkload)
	if err != nil {
		return nil, err
	}
	defer release()

	p := actorBootParams{
		activationUID:    req.GetActivationUid(),
		actorRef:         resources.ActorRef{Atespace: req.GetAtespace(), Name: req.GetActorName()},
		actorUID:         req.GetActorUid(),
		actorDirs:        req.GetActorDirs(),
		templateAtespace: req.GetActorTemplateAtespace(),
		templateName:     req.GetActorTemplateName(),
		containers:       req.GetSpec().GetContainers(),
		assetPaths:       req.GetRuntimeAssetPaths(),
		egressGateway:    req.GetEgressGateway(),
		size:             sizing.FromLimits(req.GetResources().GetLimits()),
	}
	attribution := p.actorAttribution()
	s.actorLogger.EmitLifecycleLog(ctx, "Actor starting", attribution)

	// TODO: come back and handle previous activation as at this time, I am dealing with first activation now
	//if err := s.endPreviousActivation(ctx, attribution.UID, req.GetActorDirs()); err != nil {
	//	return nil, err
	//}
	// Publish attribution before boot so stats can include startup usage.
	// TODO: similar to previous activation
	//if _, err := s.hostActor(ctx, attribution, false, p.size.MemoryBytes); err != nil {
	//	return nil, err
	//}
	//defer func() {
	//	if retErr != nil {
	//		// Detached: the RPC's context may be what failed it.
	//		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	//		defer cleanupCancel()
	//		_ = s.unhostActor(cleanupCtx, attribution.UID)
	//	}
	//}()
	if err := s.borrow.Wait(ctx); err != nil {
		return nil, err
	}

	if err := s.coldBootActorRetrying(ctx, p); err != nil {
		return nil, err
	}

	s.actorLogger.EmitLifecycleLog(ctx, "Actor started", attribution)
	slog.InfoContext(ctx, "Actor started (overlay rootfs)", slog.String("id", p.actorUID))
	return &ateworkerpb.RunWorkloadResponse{WorkerEpoch: epoch}, nil
}

// validateRuntimeAssetPaths ensures we only run assets from the actor's own
// sandbox assets dir, where atelet staged them. The dir is derived from the
// actor UID here and the request's sandbox_assets_dir must match it, so a
// request cannot name a root of its own choosing. actorDirs must have passed
// the generated validator.
func validateRuntimeAssetPaths(actorUID string, actorDirs *ateworkerpb.ActorDirs, paths map[string]string) error {
	root := actorDirs.GetSandboxAssetsDir()
	if errs := resources.ValidateSandboxAssetsDir(actorUID, root, field.NewPath("actor_dirs", "sandbox_assets_dir")); len(errs) > 0 {
		return resources.ToAPIError(errs)
	}
	var errs field.ErrorList
	for name, p := range paths {
		errs = append(errs, resources.ValidateRuntimeAssetPath(root, p, field.NewPath("runtime_asset_paths").Key(name))...)
	}
	return resources.ToAPIError(errs)
}

// beginRPC registers before checking the drain flag so shutdown cannot miss it.
func (s *AteWorkerService) beginRPC(actorUID, name string) (func(), error) {
	release := s.inFlight.Add(actorUID, name)
	if err := s.rejectIfDraining(); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// coldBootActorRetrying cold-boots the actor, retrying if thefirecracker
//
// Retrying is safe there and nowhere else: a guest that never reached its agent
// ran none of the actor's containers, so the attempt has no observable effect,
// and coldBootActor's failure path tears the whole thing down (VMM,
// network, bundle mounts) before returning. It is also the only recovery — the
// dead VM does not come back, so the alternative is failing the actor's resume.
// Every retry is logged alongside the guest's boot diagnostics, so a guest that
// dies at boot is never silent.
func (s *AteWorkerService) coldBootActorRetrying(ctx context.Context, p actorBootParams) error {
	for attempt := 1; ; attempt++ {
		err := s.coldBootActor(ctx, p)
		if err == nil || attempt >= coldBootAttempts || !errors.Is(err, errFCAgentStopped) {
			return err
		}
		slog.WarnContext(ctx, "firecracker stopped before the fc agent answered; retrying cold boot",
			slog.String("id", p.actorUID), slog.Int("attempt", attempt), slog.Any("err", err))
		// The failed attempt deactivated egress, which retires the listener
		// bound to it, so the network is rebuilt. The actor keeps its slot.
		// TODO: comeback and handle this
		//if _, err := s.hostActor(ctx, p.attribution(), false, p.size.MemoryBytes); err != nil {
		//	return err
		//}
	}
}

// coldBootActor boots the actor's firecracker from scratch and starts its
// containers, publishing the VM on the actor's hosted record. The caller holds
// the actor's lifecycle lock and owns the lifecycle logging.
func (s *AteWorkerService) coldBootActor(ctx context.Context, p actorBootParams) (retErr error) {
	//this is where the actual work happens , we create the jailer, setup the root fs etc
	//actorUID := p.actorUID

	// All of the actor's containers share the one micro-VM (which is the pod
	// sandbox): each gets its own overlay rootfs and its own kata-agent
	// CreateContainer/StartContainer, driven below after the shared boot +
	// CreateSandbox + guest networking.
	//containers := p.containers

	return nil
}
