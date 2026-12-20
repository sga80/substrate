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
// jailer.go: JailerConfig, JailerCommandBuilder, and getNumaCpuset are
// ported close to the original (that SDK has no Machine/Config/Handlers
// coupling in this part). The chroot setup below is new: the SDK's own
// jail()/LinkFilesHandler are written against its own Machine/Config/
// Handlers types, which this package doesn't have.

package fc

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	defaultJailerBin = "jailer"

	rootfsFolderName = "root"

	// cgroupVersion is always "2": the jailer defaults to v1 if
	// --cgroup-version is omitted, so this is never left for a caller to
	// forget. v2 with no --cgroup args and a missing --parent-cgroup
	// proceeds with no cgroup and no error, so callers must also pass real
	// CgroupArgs rather than relying on ParentCgroup alone.
	cgroupVersion = "2"
)

// JailerConfig is jailer-specific configuration needed to execute the
// jailer.
type JailerConfig struct {
	// GID the jailer switches to as it execs the target binary.
	GID int

	// UID the jailer switches to as it execs the target binary.
	UID int

	// ID is the unique VM identification string, which may contain
	// alphanumeric characters and hyphens. The maximum id length is
	// currently 64 characters.
	ID string

	// NumaNode represents the NUMA node the process gets assigned to.
	NumaNode int

	// ExecFile is the path to the firecracker binary that will be exec-ed by
	// the jailer.
	ExecFile string

	// JailerBinary specifies the jailer binary to be used for setting up the
	// firecracker VM jail. If the value contains no path separators, it will
	// use the PATH environment variable to get the absolute path of the
	// binary. If not specified it defaults to "jailer".
	JailerBinary string

	// ChrootBaseDir is the base folder where chroot jails are built.
	ChrootBaseDir string

	// Daemonize, when true, calls setsid() and redirects STDIN, STDOUT, and
	// STDERR to /dev/null.
	Daemonize bool

	// CgroupArgs are cgroup settings applied by the jailer. Each arg must be
	// formatted like <cgroup_file>=<value>, like "cpu.shares=10".
	CgroupArgs []string

	// ParentCgroup is the parent cgroup for the jailer. By specifying this
	// parameter, the jailer will create a new cgroup named id for the
	// microVM in the <cgroup_base>/<parent_cgroup> subfolder.
	ParentCgroup string

	// Stdout specifies the IO writer for STDOUT to use when spawning the
	// jailer.
	Stdout *os.File
	// Stderr specifies the IO writer for STDERR to use when spawning the
	// jailer.
	Stderr *os.File
	// Stdin specifies the IO reader for STDIN to use when spawning the
	// jailer.
	Stdin *os.File
}

// JailerCommandBuilder builds a jailer command.
type JailerCommandBuilder struct {
	bin      string
	id       string
	uid      int
	gid      int
	execFile string
	node     int

	chrootBaseDir string
	netNS         string
	daemonize     bool
	fcArgs        []string
	cgroupArgs    []string
	parentCgroup  string

	stdin  *os.File
	stdout *os.File
	stderr *os.File
}

// NewJailerCommandBuilder returns a new jailer command builder with its
// default value initialized.
func NewJailerCommandBuilder() JailerCommandBuilder {
	return JailerCommandBuilder{}.WithBin(defaultJailerBin)
}

// getNumaCpuset returns the CPU list assigned to a NUMA node.
func getNumaCpuset(node int) string {
	if cpus, err := os.ReadFile(fmt.Sprintf("/sys/devices/system/node/node%d/cpulist", node)); err == nil {
		return strings.TrimSuffix(string(cpus), "\n")
	}
	return ""
}

// Args returns the specified set of args to be used in command construction.
func (b JailerCommandBuilder) Args() []string {
	args := []string{}
	args = append(args, "--id", b.id)
	args = append(args, "--uid", strconv.Itoa(b.uid))
	args = append(args, "--gid", strconv.Itoa(b.gid))
	args = append(args, "--exec-file", b.execFile)
	args = append(args, "--cgroup-version", cgroupVersion)

	if cpulist := getNumaCpuset(b.node); len(cpulist) > 0 {
		args = append(args, "--cgroup", fmt.Sprintf("cpuset.mems=%d", b.node))
		args = append(args, "--cgroup", fmt.Sprintf("cpuset.cpus=%s", cpulist))
	}

	for _, cgroupArg := range b.cgroupArgs {
		args = append(args, "--cgroup", cgroupArg)
	}

	if len(b.parentCgroup) > 0 {
		args = append(args, "--parent-cgroup", b.parentCgroup)
	}

	if len(b.chrootBaseDir) > 0 {
		args = append(args, "--chroot-base-dir", b.chrootBaseDir)
	}

	if len(b.netNS) > 0 {
		args = append(args, "--netns", b.netNS)
	}

	if b.daemonize {
		args = append(args, "--daemonize")
	}

	if len(b.fcArgs) > 0 {
		args = append(args, "--")
		args = append(args, b.fcArgs...)
	}

	return args
}

// Bin returns the jailer bin path, or the default if unset.
func (b JailerCommandBuilder) Bin() string {
	return b.bin
}

// WithBin sets the jailer binary path on the builder.
func (b JailerCommandBuilder) WithBin(bin string) JailerCommandBuilder {
	b.bin = bin
	return b
}

// WithID sets the VM id on the builder.
func (b JailerCommandBuilder) WithID(id string) JailerCommandBuilder {
	b.id = id
	return b
}

// WithUID sets the uid on the builder.
func (b JailerCommandBuilder) WithUID(uid int) JailerCommandBuilder {
	b.uid = uid
	return b
}

// WithGID sets the gid on the builder.
func (b JailerCommandBuilder) WithGID(gid int) JailerCommandBuilder {
	b.gid = gid
	return b
}

// WithExecFile sets the firecracker binary path the jailer execs.
func (b JailerCommandBuilder) WithExecFile(path string) JailerCommandBuilder {
	b.execFile = path
	return b
}

// WithNumaNode sets the NUMA node the process is assigned to. This is a
// convenience that just sets the cgroup files "cpuset.mems" and
// "cpuset.cpus"; CgroupArgs values for those files take precedence if also
// set.
func (b JailerCommandBuilder) WithNumaNode(node int) JailerCommandBuilder {
	b.node = node
	return b
}

// WithCgroupArgs sets cgroup file values the jailer applies. Each arg must
// be of the form <cgroup_file>=<value>. Each call resets the cgroup
// arguments rather than appending.
func (b JailerCommandBuilder) WithCgroupArgs(cgroupArgs ...string) JailerCommandBuilder {
	b.cgroupArgs = cgroupArgs
	return b
}

// WithParentCgroup sets the parent cgroup for the jailer.
func (b JailerCommandBuilder) WithParentCgroup(parentCgroup string) JailerCommandBuilder {
	b.parentCgroup = parentCgroup
	return b
}

// WithChrootBaseDir sets the base directory chroot jails are built under.
func (b JailerCommandBuilder) WithChrootBaseDir(path string) JailerCommandBuilder {
	b.chrootBaseDir = path
	return b
}

// WithNetNS sets the path to the network namespace handle the jailer joins.
func (b JailerCommandBuilder) WithNetNS(path string) JailerCommandBuilder {
	b.netNS = path
	return b
}

// WithDaemonize sets whether stdio redirects to /dev/null.
func (b JailerCommandBuilder) WithDaemonize(daemonize bool) JailerCommandBuilder {
	b.daemonize = daemonize
	return b
}

// WithStdout sets the file used as the jailer's stdout.
func (b JailerCommandBuilder) WithStdout(stdout *os.File) JailerCommandBuilder {
	b.stdout = stdout
	return b
}

// WithStderr sets the file used as the jailer's stderr.
func (b JailerCommandBuilder) WithStderr(stderr *os.File) JailerCommandBuilder {
	b.stderr = stderr
	return b
}

// WithStdin sets the file used as the jailer's stdin.
func (b JailerCommandBuilder) WithStdin(stdin *os.File) JailerCommandBuilder {
	b.stdin = stdin
	return b
}

// WithFirecrackerArgs appends args the jailer passes through to firecracker
// itself, after the "--" separator.
func (b JailerCommandBuilder) WithFirecrackerArgs(args ...string) JailerCommandBuilder {
	b.fcArgs = args
	return b
}

// Build builds the jailer exec.Cmd.
func (b JailerCommandBuilder) Build(ctx context.Context) *exec.Cmd {
	cmd := exec.CommandContext(ctx, b.Bin(), b.Args()...)

	if b.stdin != nil {
		cmd.Stdin = b.stdin
	}
	if b.stdout != nil {
		cmd.Stdout = b.stdout
	}
	if b.stderr != nil {
		cmd.Stderr = b.stderr
	}

	return cmd
}

// ChrootWorkspaceDir is the directory the jailer chroots the firecracker
// process into: <chrootBaseDir>/<execFile base>/<id>/root. Every path the
// jailed firecracker is given (kernel image, drive files, the api socket)
// must resolve inside this directory, since the process can see nothing
// else after the jailer chroots it.
func ChrootWorkspaceDir(cfg JailerConfig) string {
	return filepath.Join(cfg.ChrootBaseDir, filepath.Base(cfg.ExecFile), cfg.ID, rootfsFolderName)
}

// LinkIntoChroot hard-links hostPath into the jailer's chroot workspace
// under the same base name, and returns the path firecracker should be
// given for it: the base name alone, since the jailed process's view of
// the filesystem is rooted at the chroot workspace.
func LinkIntoChroot(chrootDir, hostPath string) (string, error) {
	name := filepath.Base(hostPath)
	if err := os.Link(hostPath, filepath.Join(chrootDir, name)); err != nil {
		return "", fmt.Errorf("link %q into jailer chroot: %w", hostPath, err)
	}
	return name, nil
}

// BuildJailerCommand builds the exec.Cmd that starts firecracker under the
// jailer for cfg, with fcArgs passed through to firecracker after "--".
// netNS, when non-empty, is the network namespace handle the jailer joins.
func BuildJailerCommand(ctx context.Context, cfg JailerConfig, netNS string, fcArgs []string) *exec.Cmd {
	builder := NewJailerCommandBuilder().
		WithID(cfg.ID).
		WithUID(cfg.UID).
		WithGID(cfg.GID).
		WithNumaNode(cfg.NumaNode).
		WithExecFile(cfg.ExecFile).
		WithChrootBaseDir(cfg.ChrootBaseDir).
		WithDaemonize(cfg.Daemonize).
		WithCgroupArgs(cfg.CgroupArgs...).
		WithParentCgroup(cfg.ParentCgroup).
		WithFirecrackerArgs(fcArgs...).
		WithStdout(cfg.Stdout).
		WithStderr(cfg.Stderr).
		WithStdin(cfg.Stdin)

	if cfg.JailerBinary != "" {
		builder = builder.WithBin(cfg.JailerBinary)
	}
	if netNS != "" {
		builder = builder.WithNetNS(netNS)
	}

	return builder.Build(ctx)
}
