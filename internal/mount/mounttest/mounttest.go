// Package mounttest gives the tests of a package a mount namespace of their own, so that they
// can make real mounts.
package mounttest

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// inNamespace marks the process that Enter started.
const inNamespace = "LFSCSI_TEST_MOUNT_NAMESPACE"

// Enter returns in a process that has a mount namespace of its own: what the tests mount reaches
// nobody else and is gone when they end. Called in any other process, it runs the test binary
// again in a new namespace and exits with that run's result. Call it first in TestMain.
//
// Root gets a new mount namespace. Any other user also gets a user namespace in which it is
// root. Where the kernel does not allow that, the tests fail.
func Enter() {
	if os.Getenv(inNamespace) != "" {
		// Nothing mounted from here on may reach the namespace the tests were started in.
		if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
			fail("making the mounts of the test namespace private", err)
		}
		return
	}

	binary, err := os.Executable()
	if err != nil {
		fail("finding the test binary", err)
	}
	cmd := exec.Command(binary, os.Args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), inNamespace+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWNS}
	if uid := os.Geteuid(); uid != 0 {
		cmd.SysProcAttr.Cloneflags |= syscall.CLONE_NEWUSER
		cmd.SysProcAttr.UidMappings = []syscall.SysProcIDMap{{ContainerID: 0, HostID: uid, Size: 1}}
		cmd.SysProcAttr.GidMappings = []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getegid(), Size: 1}}
	}

	err = cmd.Run()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		os.Exit(exit.ExitCode())
	}
	if err != nil {
		fail("starting the tests in a mount namespace", err)
	}
	os.Exit(0)
}

// fail ends the test run with what went wrong and what the tests need.
func fail(what string, err error) {
	fmt.Fprintf(os.Stderr, "%s: %v\n"+
		"These tests mount file systems. Run them as root, or as a user whose user namespaces may mount.\n"+
		"Ubuntu 24.04 and later restrict those through AppArmor (kernel.apparmor_restrict_unprivileged_userns).\n", what, err)
	os.Exit(1)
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
