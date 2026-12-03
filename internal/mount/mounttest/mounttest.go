// Package mounttest gives the tests of a package a mount namespace of their own, so that they
// can make real mounts.
package mounttest

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// inNamespace marks the processes that Enter starts: a probe first, then the tests.
const (
	inNamespace = "LFSCSI_TEST_MOUNT_NAMESPACE"
	asProbe     = "probe"
	asTests     = "tests"
)

const hint = "These tests mount file systems. Run them as root, or as a user whose user namespaces may mount.\n" +
	"Ubuntu 24.04 and later restrict those through AppArmor (kernel.apparmor_restrict_unprivileged_userns)."

// errNoNamespace is why the process has no mount namespace of its own, if it has none.
var errNoNamespace = errors.New("mounttest.Enter was not called in TestMain")

// Enter gives the tests a mount namespace of their own: what they mount reaches nobody else and
// is gone when they end. Call it first in TestMain.
//
// Enter runs the test binary again in a new namespace and exits with that run's result; in that
// second process it returns. Root gets a new mount namespace. Any other user also gets a user
// namespace in which it is root. Where the kernel does not allow that, Enter returns in the
// first process: tests that mount nothing run as usual, and Require fails the others.
func Enter() {
	switch os.Getenv(inNamespace) {
	case asProbe:
		if err := makePrivate(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	case asTests:
		if err := makePrivate(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		errNoNamespace = nil
		return
	}

	// The probe finds out whether mounting works in a new namespace before the tests depend on
	// it.
	var refusal bytes.Buffer
	probe, err := inNewNamespace(asProbe)
	if err == nil {
		probe.Stderr = &refusal
		err = probe.Run()
	}
	if err != nil {
		errNoNamespace = fmt.Errorf("no mount namespace for the tests: %w: %s", err, strings.TrimSpace(refusal.String()))
		return
	}

	tests, err := inNewNamespace(asTests, os.Args[1:]...)
	if err == nil {
		tests.Stdin, tests.Stdout, tests.Stderr = os.Stdin, os.Stdout, os.Stderr
		err = tests.Run()
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		os.Exit(exit.ExitCode())
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "running the tests in a mount namespace:", err)
		os.Exit(1)
	}
	os.Exit(0)
}

// Require fails a test that mounts when the process has no mount namespace of its own.
func Require(t testing.TB) {
	t.Helper()
	if errNoNamespace != nil {
		t.Fatalf("%v\n%s", errNoNamespace, hint)
	}
}

// inNewNamespace prepares a run of the test binary in a new mount namespace.
func inNewNamespace(as string, args ...string) (*exec.Cmd, error) {
	binary, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(binary, args...)
	cmd.Env = append(os.Environ(), inNamespace+"="+as)
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWNS}
	if uid := os.Geteuid(); uid != 0 {
		cmd.SysProcAttr.Cloneflags |= syscall.CLONE_NEWUSER
		cmd.SysProcAttr.UidMappings = []syscall.SysProcIDMap{{ContainerID: 0, HostID: uid, Size: 1}}
		cmd.SysProcAttr.GidMappings = []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getegid(), Size: 1}}
	}
	return cmd, nil
}

// makePrivate stops what is mounted from here on from reaching the namespace the process was
// started from.
func makePrivate() error {
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("making the mounts of a new namespace private: %w", err)
	}
	return nil
}

// Count returns how many mounts the mount table of the process lists at path.
func Count(t testing.TB, path string) int {
	t.Helper()
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	n := 0
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		// The fifth field is the mount point.
		if fields := strings.Fields(scanner.Text()); len(fields) > 4 && fields[4] == path {
			n++
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return n
}
