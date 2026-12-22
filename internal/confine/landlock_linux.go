//go:build linux

package confine

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	fsExecute    = 1 << 0
	fsWriteFile  = 1 << 1
	fsReadFile   = 1 << 2
	fsReadDir    = 1 << 3
	fsRemoveDir  = 1 << 4
	fsRemoveFile = 1 << 5
	fsMakeDir    = 1 << 7
	fsRefer      = 1 << 13
	fsTruncate   = 1 << 14

	// handledAccess is every filesystem right through ABI 3. The policy relies
	// on REFER (ABI 2) to stop cross-directory rename and link, and on TRUNCATE
	// (ABI 3) to stop truncation; an older ABI leaves those operations open.
	handledAccess = 1<<15 - 1
)

// ABI reports the kernel Landlock ABI, or an error when it cannot enforce
// every right the policy depends on.
func ABI() (int, error) {
	abi, _, errno := syscall.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if errno != 0 {
		return 0, fmt.Errorf("landlock is unavailable: %w", errno)
	}
	if int(abi) < RequiredABI {
		return int(abi), fmt.Errorf("landlock ABI %d does not handle REFER and TRUNCATE; ABI %d or later is required", abi, RequiredABI)
	}
	return int(abi), nil
}

func apply(policy Policy) error {
	abi, err := ABI()
	if err != nil {
		return err
	}
	attr := unix.LandlockRulesetAttr{Access_fs: handledAccess}
	size := unsafe.Sizeof(attr.Access_fs)
	if abi >= SignalABI {
		attr.Scoped = unix.LANDLOCK_SCOPE_SIGNAL
		size = unsafe.Sizeof(attr)
	}
	fd, _, errno := syscall.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&attr)), size, 0)
	if errno != 0 {
		return fmt.Errorf("create Landlock ruleset: %w", errno)
	}
	defer syscall.Close(int(fd))
	add := func(path string, flags int, kind uint32, access uint64) error {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return fmt.Errorf("landlock path is not absolute and clean: %s", path)
		}
		target, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC|flags, 0)
		if err != nil {
			return fmt.Errorf("open Landlock path %s: %w", path, err)
		}
		defer unix.Close(target)
		var stat unix.Stat_t
		if err := unix.Fstat(target, &stat); err != nil {
			return fmt.Errorf("stat Landlock path %s: %w", path, err)
		}
		if stat.Mode&unix.S_IFMT != kind {
			return fmt.Errorf("landlock path %s has the wrong file type", path)
		}
		rule := make([]byte, 12)
		binary.LittleEndian.PutUint64(rule, access)
		binary.LittleEndian.PutUint32(rule[8:], uint32(target))
		if _, _, errno := syscall.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, fd, unix.LANDLOCK_RULE_PATH_BENEATH, uintptr(unsafe.Pointer(&rule[0])), 0, 0, 0); errno != 0 {
			return fmt.Errorf("add Landlock rule %s: %w", path, errno)
		}
		return nil
	}
	if err := add("/", unix.O_DIRECTORY, unix.S_IFDIR, fsExecute|fsReadFile|fsReadDir); err != nil {
		return err
	}
	for _, dir := range policy.Writable {
		if err := add(dir, unix.O_DIRECTORY|unix.O_NOFOLLOW, unix.S_IFDIR, handledAccess); err != nil {
			return err
		}
	}
	for _, dir := range policy.LockDirectories {
		if err := add(dir, unix.O_DIRECTORY|unix.O_NOFOLLOW, unix.S_IFDIR, fsMakeDir|fsRemoveDir); err != nil {
			return err
		}
	}
	if policy.PTYDirectory != "" {
		if policy.PTYDirectory != "/dev/pts" {
			return fmt.Errorf("unsupported PTY directory: %s", policy.PTYDirectory)
		}
		if err := add(policy.PTYDirectory, unix.O_DIRECTORY, unix.S_IFDIR, fsExecute|fsReadFile|fsWriteFile|fsTruncate); err != nil {
			return fmt.Errorf("grant PTY slave access: %w", err)
		}
	}
	for _, path := range policy.Files {
		if err := add(path, unix.O_NOFOLLOW, unix.S_IFREG, fsReadFile|fsWriteFile|fsTruncate); err != nil {
			return err
		}
	}
	for _, path := range append(append([]string(nil), policy.Devices...), terminalDevices()...) {
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			continue
		}
		if err := add(resolved, 0, unix.S_IFCHR, fsReadFile|fsWriteFile|fsTruncate); err != nil {
			return err
		}
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("set no_new_privs: %w", err)
	}
	if _, _, errno := syscall.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, fd, 0, 0); errno != 0 {
		return fmt.Errorf("restrict with Landlock: %w", errno)
	}
	return nil
}

// terminalDevices returns the pseudo-terminals on the standard streams, so a
// harness can reopen its own terminal but no other.
func terminalDevices() []string {
	var devices []string
	for fd := 0; fd <= 2; fd++ {
		target, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd))
		if err == nil && filepath.Dir(target) == "/dev/pts" {
			devices = append(devices, target)
		}
	}
	return devices
}
