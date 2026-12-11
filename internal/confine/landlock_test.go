package confine

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// runConfined execs script under policy in a child test process and returns
// its combined output.
func runConfined(t *testing.T, policy Policy, script string, env ...string) (string, error) {
	t.Helper()
	encoded, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestConfineChildProcess$")
	cmd.Env = append(append(os.Environ(), "CONFINE_POLICY="+string(encoded), "CONFINE_SCRIPT="+script, MarkerEnv+"=0"), env...)
	output, err := cmd.CombinedOutput()
	return string(output), err
}

func requireLandlock(t *testing.T) {
	t.Helper()
	if _, err := ABI(); err != nil {
		t.Skip(err)
	}
}

func TestConfinedNestedChildCannotWriteRenameLinkOrTruncateOutside(t *testing.T) {
	requireLandlock(t)
	root := t.TempDir()
	allowed := filepath.Join(root, "allowed")
	outside := filepath.Join(root, "outside")
	for _, dir := range []string{allowed, outside} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	victim := filepath.Join(outside, "victim")
	if err := os.WriteFile(victim, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := `
cd "$ROOT"
printf '%s' "$POSSE_LANDLOCK_CONFINE" > allowed/marker
sh -c '
for step in write rename link truncate; do
  case $step in
    write) printf x > outside/new ;;
    rename) mv outside/victim allowed/moved ;;
    link) ln outside/victim allowed/linked ;;
    truncate) truncate -s 0 outside/victim ;;
  esac 2>/dev/null && echo "$step allowed" || echo "$step denied"
done'
`
	output, err := runConfined(t, Policy{Writable: []string{allowed}, Devices: []string{os.DevNull}, Home: outside}, script, "ROOT="+root)
	if err != nil {
		t.Fatalf("confined child = %v, output %s", err, output)
	}
	for _, step := range []string{"write", "rename", "link", "truncate"} {
		if !strings.Contains(output, step+" denied") {
			t.Fatalf("%s outside the writable set was not denied: %s", step, output)
		}
	}
	if got, err := os.ReadFile(victim); err != nil || string(got) != "original" {
		t.Fatalf("outside file = %q, %v; want unchanged", got, err)
	}
	if _, err := os.Stat(filepath.Join(outside, "new")); !os.IsNotExist(err) {
		t.Fatalf("outside file was created: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(allowed, "marker")); err != nil || string(got) != outside {
		t.Fatalf("confined process marker = %q, %v; want the Posse home %s", got, err, outside)
	}
}

func TestConfinedProcessCanOpenPTYItAllocates(t *testing.T) {
	requireLandlock(t)
	output, err := runConfined(t, Policy{Devices: []string{"/dev/ptmx", os.DevNull}, PTYDirectory: "/dev/pts"}, `exec "$TEST_BINARY" -test.run='^TestConfinedPTYChild$'`, "TEST_BINARY="+os.Args[0], "CONFINE_PTY_CHILD=1")
	if err != nil {
		t.Fatalf("confined process could not open its allocated PTY: %v, output %s", err, output)
	}
}

func TestConfinedLockDirectoryAllowsMkdirLocksButNotFileReplacement(t *testing.T) {
	requireLandlock(t)
	root := t.TempDir()
	config := filepath.Join(root, "config")
	if err := os.Mkdir(config, 0o700); err != nil {
		t.Fatal(err)
	}
	credential := filepath.Join(config, "auth.json")
	if err := os.WriteFile(credential, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := `
cd "$CONFIG"
mkdir auth.json.lock && rmdir auth.json.lock && echo "lock ok"
printf changed > auth.json 2>/dev/null && echo "write allowed" || echo "write denied"
rm -f auth.json 2>/dev/null && echo "remove allowed" || echo "remove denied"
printf changed > ../replacement 2>/dev/null; mv -f ../replacement auth.json 2>/dev/null && echo "replace allowed" || echo "replace denied"
printf x > new-file 2>/dev/null && echo "create allowed" || echo "create denied"
`
	output, err := runConfined(t, Policy{LockDirectories: []string{config}, Devices: []string{os.DevNull}}, script, "CONFIG="+config)
	if err != nil {
		t.Fatalf("confined child = %v, output %s", err, output)
	}
	for _, want := range []string{"lock ok", "write denied", "remove denied", "replace denied", "create denied"} {
		if !strings.Contains(output, want) {
			t.Fatalf("lock directory output missing %q: %s", want, output)
		}
	}
	if got, err := os.ReadFile(credential); err != nil || string(got) != "secret" {
		t.Fatalf("credential = %q, %v; want unchanged", got, err)
	}
}

func TestConfinedFileRuleRefusesSymlinkAndGrantsRegularFile(t *testing.T) {
	requireLandlock(t)
	root := t.TempDir()
	database := filepath.Join(root, "posse.db")
	target := filepath.Join(root, "elsewhere")
	link := filepath.Join(root, "posse.db-wal")
	for _, path := range []string{database, target} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	output, err := runConfined(t, Policy{Files: []string{database, link}}, `printf x > "$TARGET"`, "TARGET="+target)
	if err == nil || !strings.Contains(output, "posse.db-wal") {
		t.Fatalf("symlinked file rule = %v, output %s; want refusal naming the link", err, output)
	}
	if got, _ := os.ReadFile(target); len(got) != 0 {
		t.Fatalf("symlink target was written: %q", got)
	}
	output, err = runConfined(t, Policy{Files: []string{database}}, `printf x > "$DB"`, "DB="+database)
	if err != nil {
		t.Fatalf("regular file rule = %v, output %s", err, output)
	}
	if got, _ := os.ReadFile(database); string(got) != "x" {
		t.Fatalf("granted file = %q, want x", got)
	}
}

func TestConfineExecDoesNotRunTargetWhenSetupFails(t *testing.T) {
	root := t.TempDir()
	targetMarker := filepath.Join(root, "target-ran")
	output, err := runConfined(t, Policy{Writable: []string{filepath.Join(root, "missing")}}, `printf ran > "$MARKER"`, "MARKER="+targetMarker)
	if err == nil {
		t.Fatalf("exec succeeded with a missing writable path: %s", output)
	}
	if _, err := os.Stat(targetMarker); !os.IsNotExist(err) {
		t.Fatalf("target ran without confinement: %v", err)
	}
}

func TestConfinedPTYChild(t *testing.T) {
	if os.Getenv("CONFINE_PTY_CHILD") == "" {
		return
	}
	master, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(master)
	if err := unix.IoctlSetPointerInt(master, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	number, err := unix.IoctlGetInt(master, unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := unix.Open(filepath.Join("/dev/pts", strconv.Itoa(number)), unix.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	unix.Close(slave)
}

func TestConfineChildProcess(t *testing.T) {
	encoded := os.Getenv("CONFINE_POLICY")
	if encoded == "" {
		return
	}
	var policy Policy
	if err := json.Unmarshal([]byte(encoded), &policy); err != nil {
		t.Fatal(err)
	}
	command := []string{"/bin/sh", "-c", os.Getenv("CONFINE_SCRIPT")}
	if err := Exec(policy, command[0], command, os.Environ()); err != nil {
		t.Fatal(err)
	}
}
