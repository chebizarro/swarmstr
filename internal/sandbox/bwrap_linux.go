//go:build amd64 || arm64

package sandbox

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path"
	"runtime"

	"golang.org/x/sys/unix"
)

func init() { mustRegisterBackend(nativeDriver{name: "bwrap", run: runBwrap}) }

func runBwrap(ctx context.Context, cfg Config, argv []string, workdir string, run func(*exec.Cmd) (Result, error)) (Result, error) {
	// Use the system package, not an executable from the daemon's PATH or workspace.
	const launcher = "/usr/bin/bwrap"
	args := []string{"--unshare-user", "--disable-userns", "--unshare-pid", "--unshare-ipc", "--unshare-net", "--unshare-uts", "--cap-drop", "ALL", "--die-with-parent", "--new-session", "--clearenv",
		"--proc", "/proc", "--remount-ro", "/proc", "--dev", "/dev", "--tmpfs", "/tmp", "--dir", "/tmp/home",
		"--setenv", "PATH", nativePATH, "--setenv", "LANG", "C", "--setenv", "HOME", "/tmp/home", "--setenv", "TMPDIR", "/tmp"}
	// Read-only distribution runtime, not a wholesale bind of the host / or /etc.
	for _, dir := range []string{"/usr/bin", "/usr/lib", "/usr/lib64", "/bin", "/lib", "/lib64"} {
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return Result{}, err
		}
		args = append(args, "--ro-bind", dir, dir)
	}
	dir := "/tmp/home"
	if cfg.WorkspaceDir != "" {
		mode := "--ro-bind"
		if cfg.WorkspaceAccess == "read_write" {
			mode = "--bind"
		}
		args = append(args, mode, cfg.WorkspaceDir, "/workspace")
		dir = "/workspace"
		if workdir != "" {
			if !path.IsAbs(workdir) {
				workdir = path.Join(dir, workdir)
			}
			workdir = path.Clean(workdir)
			if !nativeContains(dir, workdir) {
				return Result{}, fmt.Errorf("workdir must be inside /workspace")
			}
			dir = workdir
		}
	} else if workdir != "" {
		return Result{}, fmt.Errorf("workdir requires an approved workspace")
	}
	fd, err := unix.MemfdCreate("metiq-seccomp", unix.MFD_CLOEXEC)
	if err != nil {
		return Result{}, fmt.Errorf("create seccomp fd: %w", err)
	}
	filter := os.NewFile(uintptr(fd), "metiq-seccomp")
	defer filter.Close()
	if err := binary.Write(filter, binary.LittleEndian, bwrapFilter()); err != nil {
		return Result{}, err
	}
	if _, err := filter.Seek(0, 0); err != nil {
		return Result{}, err
	}
	args = append(args, "--remount-ro", "/", "--seccomp", "3", "--chdir", dir, "--")
	cmd := exec.CommandContext(ctx, launcher, append(args, argv...)...)
	cmd.Dir = "/"
	cmd.Env = []string{"PATH=" + nativePATH, "LANG=C"}
	cmd.ExtraFiles = []*os.File{filter}
	return run(cmd)
}

// Namespace isolation does not block filesystem Unix sockets in an approved
// bind. Deny socket creation/connect and async syscall submission as well as
// namespace/mount control and selected privileged kernel interfaces. Reject
// non-native syscall ABIs (including x32) rather than filtering wrong numbers.
func bwrapFilter() []unix.SockFilter {
	arch := uint32(unix.AUDIT_ARCH_AARCH64)
	if runtime.GOARCH == "amd64" {
		arch = unix.AUDIT_ARCH_X86_64
	}
	const load = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
	const eq = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
	const ret = unix.BPF_RET | unix.BPF_K
	filter := []unix.SockFilter{
		{Code: load, K: 4}, {Code: eq, K: arch, Jt: 1}, {Code: ret, K: unix.SECCOMP_RET_KILL_PROCESS},
		{Code: load, K: 0}, {Code: unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K, K: 1 << 30, Jf: 1}, {Code: ret, K: unix.SECCOMP_RET_KILL_PROCESS},
		{Code: eq, K: unix.SYS_CLONE3, Jf: 1}, {Code: ret, K: unix.SECCOMP_RET_ERRNO | uint32(unix.ENOSYS)},
	}
	for _, nr := range []uint32{unix.SYS_SOCKET, unix.SYS_CONNECT, unix.SYS_IO_URING_SETUP, unix.SYS_IO_URING_ENTER, unix.SYS_IO_URING_REGISTER,
		unix.SYS_UNSHARE, unix.SYS_SETNS, unix.SYS_MOUNT, unix.SYS_UMOUNT2, unix.SYS_PIVOT_ROOT, unix.SYS_MOVE_MOUNT, unix.SYS_OPEN_TREE,
		unix.SYS_FSOPEN, unix.SYS_FSCONFIG, unix.SYS_FSMOUNT, unix.SYS_FSPICK, unix.SYS_MOUNT_SETATTR, unix.SYS_OPEN_BY_HANDLE_AT,
		unix.SYS_BPF, unix.SYS_PTRACE, unix.SYS_PERF_EVENT_OPEN, unix.SYS_USERFAULTFD, unix.SYS_KEYCTL, unix.SYS_ADD_KEY, unix.SYS_REQUEST_KEY} {
		filter = append(filter, unix.SockFilter{Code: eq, K: nr, Jf: 1}, unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)})
	}
	return append(filter, unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_ALLOW})
}
