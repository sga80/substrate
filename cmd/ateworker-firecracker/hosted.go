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
	"go.ate.dev/substrate/internal/ateworker/actornet"
	"go.ate.dev/substrate/internal/resources"
	"go.ate.dev/substrate/internal/workerstats"
)

type hostedActor struct {
	// Immutable after admission.
	attribution resources.ActorAttribution //nolint:unused // not read yet; set once actor admission is implemented
	// Mutable fields are guarded by actorsMu.
	network *actornet.SandboxSession //nolint:unused // not read yet; set once actor networking is implemented
	// Nil until boot publishes the VM.
	vm *runningActor //nolint:unused // not read yet; set once VM boot is implemented
	// usage is this activation's epoch, CPU baseline, and latest sample.
	// Immutable after admission.
	usage *workerstats.Activation //nolint:unused // not read yet; set once usage sampling is implemented
	// memoryBytes is the actor's memory limit, what it books on the worker.
	// Immutable after admission.
	memoryBytes int64 //nolint:unused // not read yet; set once actor admission is implemented
}
