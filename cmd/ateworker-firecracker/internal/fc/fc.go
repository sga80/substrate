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

// Package fc drives a single firecracker instance over its REST api-socket:
// configure the guest (boot-source, drives, pmem, vsock, machine-config),
// start it, and snapshot/restore it. No generated client: firecracker's own
// API surface here is a handful of simple PUT calls, so this talks plain
// net/http over the api-socket the same way internal/ch does for
// cloud-hypervisor.
package fc

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrNotReady matches the error WaitReady returns when the api-socket did
// not answer before its deadline.
var ErrNotReady = errors.New("firecracker api socket not ready")

// notReadyError is WaitReady's deadline error. It matches ErrNotReady.
type notReadyError struct {
	apiSocket string
	deadline  time.Duration
}

func (e *notReadyError) Error() string {
	return fmt.Sprintf("firecracker api socket %q not ready after %s", e.apiSocket, e.deadline)
}

func (e *notReadyError) Is(target error) bool { return target == ErrNotReady }

// Client talks to one firecracker VMM over its unix api-socket.
type Client struct {
	apiSocket string
	api       *apiClient
}

// NewClient returns a Client bound to a firecracker api-socket path. The
// socket need not exist yet; use WaitReady to block until the VMM answers.
func NewClient(apiSocket string) *Client {
	return &Client{apiSocket: apiSocket, api: newAPIClient(apiSocket)}
}

// InstanceInfo is what GET / reports about the running instance.
type InstanceInfo struct {
	ID         string `json:"id"`
	AppName    string `json:"app_name"`
	State      string `json:"state"`
	VMMVersion string `json:"vmm_version"`
}

// Describe reports what the VMM says about itself via GET /, or an error if
// the api-socket does not answer.
func (c *Client) Describe(ctx context.Context) (InstanceInfo, error) {
	var info InstanceInfo
	if err := c.api.getJSON(ctx, "/", &info); err != nil {
		return InstanceInfo{}, err
	}
	return info, nil
}

// WaitReady blocks until the api-socket answers GET / or the deadline
// passes, returning what that answer said.
func (c *Client) WaitReady(ctx context.Context, deadline time.Duration) (InstanceInfo, error) {
	end := time.Now().Add(deadline)
	for {
		info, err := c.Describe(ctx)
		if err == nil {
			return info, nil
		}
		if !time.Now().Before(end) {
			return InstanceInfo{}, &notReadyError{apiSocket: c.apiSocket, deadline: deadline}
		}
		select {
		case <-ctx.Done():
			return InstanceInfo{}, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}
