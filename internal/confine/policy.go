// Package confine applies a Landlock write policy and then execs a Worker
// harness, so the harness and every process it starts inherit the policy.
package confine

// RequiredABI is the oldest Landlock ABI that handles REFER and TRUNCATE.
const RequiredABI = 3

// SignalABI is the oldest Landlock ABI that can scope signals.
const SignalABI = 6

// MarkerEnv holds Policy.Home in the environment of a confined process.
const MarkerEnv = "POSSE_LANDLOCK_CONFINE"

// Policy lists the only paths a confined process may change. Everything else
// stays readable and executable.
type Policy struct {
	// Writable directories grant every right beneath them.
	Writable []string `json:"writable"`
	// LockDirectories grant only creating and removing directories, for
	// harnesses that take mkdir locks beside files they must not replace.
	LockDirectories []string `json:"lock_directories,omitempty"`
	// Files are regular files that may be read, written and truncated. A
	// symlink or another file type is refused.
	Files []string `json:"files"`
	// Devices are character devices that may be opened for writing.
	Devices []string `json:"devices,omitempty"`
	// PTYDirectory grants access to the PTY slave devices under /dev/pts.
	PTYDirectory string `json:"pty_directory,omitempty"`
	// RuntimeDir replaces XDG_RUNTIME_DIR, whose sockets reach the User's
	// service manager. It lies beneath a Writable directory.
	RuntimeDir string `json:"runtime_dir,omitempty"`
	// PrivateTmp must be mounted as /tmp, which is then writable.
	PrivateTmp string `json:"private_tmp,omitempty"`
	// Home is the Posse home whose files, other than Files, stay read-only.
	Home string `json:"home"`
}
