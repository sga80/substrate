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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
)

// apiBase is a placeholder host; the real transport always dials the unix
// api-socket, so the host portion of the URL is ignored.
const apiBase = "http://localhost"

// apiClient speaks firecracker's REST API over its unix api-socket.
type apiClient struct {
	http *http.Client
}

func newAPIClient(socketPath string) *apiClient {
	return &apiClient{
		http: &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, "unix", socketPath)
				},
			},
		},
	}
}

// errorBody is firecracker's error response shape on a non-2xx status.
type errorBody struct {
	FaultMessage string `json:"fault_message"`
}

// apiError formats a non-2xx response, preferring the decoded fault_message
// over the raw body: firecracker's error responses are structured JSON, not
// free text, so a one-line message reads better than the whole body.
func apiError(method, path string, status int, body []byte) error {
	var e errorBody
	if json.Unmarshal(body, &e) == nil && e.FaultMessage != "" {
		return fmt.Errorf("%s %s: status %d: %s", method, path, status, e.FaultMessage)
	}
	return fmt.Errorf("%s %s: status %d: %s", method, path, status, bytes.TrimSpace(body))
}

// getJSON issues a GET and decodes the 2xx JSON response into out.
func (c *apiClient) getJSON(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiBase+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return apiError(http.MethodGet, path, resp.StatusCode, b)
	}
	return json.Unmarshal(b, out)
}

// put issues a PUT with an optional JSON body and checks for a 2xx status.
func (c *apiClient) put(ctx context.Context, path string, body any) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, apiBase+path, rdr)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return apiError(http.MethodPut, path, resp.StatusCode, msg)
	}
	return nil
}
