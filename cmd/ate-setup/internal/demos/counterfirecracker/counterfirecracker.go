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

package counterfirecracker

import (
	"go.ate.dev/substrate/cmd/ate-setup/internal/demos"
	"go.ate.dev/substrate/cmd/ate-setup/internal/steps"
	"go.ate.dev/substrate/internal/resources"
)

const namespace = "ate-demo-counter-firecracker"

func init() {
	demos.Register(&demos.Substrate{
		DemoName:           "demo-counter-firecracker",
		Short:              "The counter demo on firecracker workers",
		WorkerPoolManifest: "demos/counter/counter-firecracker.yaml.tmpl",
		Deployments:        []steps.TemplateRef{{Atespace: namespace, Name: "counter-firecracker"}},
		Templates: []demos.SubstrateTemplate{{
			Manifest: "demos/counter/counter-firecracker-template.yaml.tmpl",
			Ref:      resources.ActorTemplateRef{Atespace: namespace, Name: "counter-firecracker"},
		}},
		GoldenTimeout: demos.MicroVMGoldenTimeout,
	})
}
