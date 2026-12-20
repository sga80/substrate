// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License"). You may
// not use this file except in compliance with the License. A copy of the
// License is located at
//
//	http://aws.amazon.com/apache2.0/
//
// or in the "license" file accompanying this file. This file is distributed
// on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
// express or implied. See the License for the specific language governing
// permissions and limitations under the License.
//
// Adapted from github.com/firecracker-microvm/firecracker-go-sdk's
// vsock/dial.go: the CONNECT/OK handshake (tryConnect, connectMsg, the
// read/write-with-deadline helpers) is kept close to the original, since
// it's just implementing the protocol firecracker's own docs specify
// (docs/vsock.md#host-initiated-connections). The retry wrapper is
// simplified to a plain loop with fixed timeouts, matching fc.go's
// WaitReady, instead of the original's logrus logger and DialOption
// configurability.

package fc

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

const (
	vsockDialTimeout       = 100 * time.Millisecond
	vsockRetryInterval     = 100 * time.Millisecond
	vsockConnectMsgTimeout = 100 * time.Millisecond
	vsockAckMsgTimeout     = time.Second
)

// DialVsock connects to the firecracker host-side vsock unix socket at
// udsPath, requesting the guest-side listener at port. It retries on a
// temporary failure (the guest's listener isn't up yet) until it succeeds,
// a non-temporary failure occurs, the deadline passes, or ctx is done.
func DialVsock(ctx context.Context, udsPath string, port uint32, deadline time.Duration) (net.Conn, error) {
	end := time.Now().Add(deadline)
	for {
		conn, err := tryConnectVsock(udsPath, port)
		if err == nil {
			return conn, nil
		}
		if !isTemporaryNetErr(err) {
			return nil, fmt.Errorf("non-temporary vsock dial failure: %w", err)
		}
		if !time.Now().Before(end) {
			return nil, fmt.Errorf("vsock %q port %d not reachable after %s: %w", udsPath, port, deadline, err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(vsockRetryInterval):
		}
	}
}

// connectMsg is the message a host-side connection must write after
// connecting to a firecracker vsock unix socket, to establish a connection
// with a guest-side listener at port. See firecracker's docs/vsock.md,
// "Host-initiated connections".
func connectMsg(port uint32) string {
	return fmt.Sprintf("CONNECT %d\n", port)
}

// tryConnectVsock dials udsPath, writes the CONNECT message for port, and
// waits for firecracker's "OK <assigned_hostside_port>\n" acknowledgment.
func tryConnectVsock(udsPath string, port uint32) (conn net.Conn, err error) {
	conn, err = net.DialTimeout("unix", udsPath, vsockDialTimeout)
	if err != nil {
		return nil, fmt.Errorf("failed to dial %q within %s: %w", udsPath, vsockDialTimeout, err)
	}
	defer func() {
		if err != nil {
			conn.Close()
		}
	}()

	msg := connectMsg(port)
	if err = writeWithDeadline(conn, msg, vsockConnectMsgTimeout); err != nil {
		return nil, connectMsgError{cause: fmt.Errorf("failed to write %q within %s: %w", msg, vsockConnectMsgTimeout, err)}
	}

	line, err := readLineWithDeadline(conn, vsockAckMsgTimeout)
	if err != nil {
		return nil, ackError{cause: fmt.Errorf(`failed to read "OK <port>" within %s: %w`, vsockAckMsgTimeout, err)}
	}

	// The line is "OK <assigned_hostside_port>\n"; the assigned port isn't
	// needed here.
	if !strings.HasPrefix(line, "OK ") {
		return nil, ackError{cause: fmt.Errorf(`expected to read "OK <port>", but instead read %q`, line)}
	}
	return conn, nil
}

// readLineWithDeadline reads up to and including the next newline, failing
// if it doesn't complete within timeout. It resets the connection's
// deadline to none before returning; it's only meant for the connect/ack
// handshake, not general reads after the vsock connection is established.
func readLineWithDeadline(conn net.Conn, timeout time.Duration) (string, error) {
	conn.SetDeadline(time.Now().Add(timeout))
	defer conn.SetDeadline(time.Time{})
	return bufio.NewReaderSize(conn, 32).ReadString('\n')
}

// writeWithDeadline writes msg in full, failing if it doesn't complete
// within timeout. It resets the connection's deadline to none before
// returning; it's only meant for the connect/ack handshake, not general
// writes after the vsock connection is established.
func writeWithDeadline(conn net.Conn, msg string, timeout time.Duration) error {
	conn.SetDeadline(time.Now().Add(timeout))
	defer conn.SetDeadline(time.Time{})

	n, err := conn.Write([]byte(msg))
	if err != nil {
		return err
	}
	if n != len(msg) {
		return fmt.Errorf("incomplete write, expected %d bytes but wrote %d", len(msg), n)
	}
	return nil
}

// connectMsgError reports a failure writing the CONNECT message. Not
// temporary: a write failure here means the socket itself is broken.
type connectMsgError struct {
	cause error
}

func (e connectMsgError) Error() string {
	return fmt.Errorf("vsock connect message failure: %w", e.cause).Error()
}
func (e connectMsgError) Temporary() bool { return false }
func (e connectMsgError) Timeout() bool   { return false }

// ackError reports a failure reading firecracker's "OK <port>"
// acknowledgment. Temporary: this is the case when the guest-side listener
// (fc-agent) isn't up yet, which is exactly what a cold boot's caller
// should retry through.
type ackError struct {
	cause error
}

func (e ackError) Error() string   { return fmt.Errorf("vsock ack message failure: %w", e.cause).Error() }
func (e ackError) Temporary() bool { return true }
func (e ackError) Timeout() bool   { return false }

// isTemporaryNetErr reports whether err is retriable.
func isTemporaryNetErr(err error) bool {
	var netErr net.Error
	return err != nil && errors.As(err, &netErr) && netErr.Temporary()
}
