// Package mount makes and removes the read-only bind mounts that put a tree into a pod.
package mount

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// BindReadOnly makes the directory source visible at the directory target, read-only and without
// set-user-ID programs or device files. A target that already shows source is not mounted a
// second time, so the call can be repeated.
func BindReadOnly(source, target string) error {
	bound, err := showsSame(source, target)
	if err != nil {
		return err
	}
	if !bound {
		if err := unix.Mount(source, target, "", unix.MS_BIND, ""); err != nil {
			return fmt.Errorf("binding %s to %s: %w", source, target, err)
		}
	}
	if err := restrict(target); err != nil {
		if !bound {
			// A mount that stayed writable must not be left behind.
			err = errors.Join(err, Unmount(target))
		}
		return err
	}
	return nil
}

// showsSame reports whether target is the directory source itself. A directory has one name, so
// that is the case only where source is mounted at target.
func showsSame(source, target string) (bool, error) {
	src, err := os.Stat(source)
	if err != nil {
		return false, err
	}
	dst, err := os.Lstat(target)
	if err != nil {
		return false, err
	}
	if !src.IsDir() || !dst.IsDir() {
		return false, fmt.Errorf("binding %s to %s: both must be directories", source, target)
	}
	return os.SameFile(src, dst), nil
}

// restrict makes the bind mount at target read-only. A bind mount starts with the flags of the
// mount it was made from, and remounting replaces them, so noexec is kept if it is set: the
// kernel refuses to drop it in a user namespace, and dropping it elsewhere would allow more than
// the filesystem the tree is stored on does.
func restrict(target string) error {
	var st unix.Statfs_t
	if err := unix.Statfs(target, &st); err != nil {
		return fmt.Errorf("reading the mount flags of %s: %w", target, err)
	}
	flags := uintptr(unix.MS_BIND | unix.MS_REMOUNT | unix.MS_RDONLY | unix.MS_NOSUID | unix.MS_NODEV)
	if uint64(st.Flags)&unix.ST_NOEXEC != 0 {
		flags |= unix.MS_NOEXEC
	}
	if err := unix.Mount("", target, "", flags, ""); err != nil {
		return fmt.Errorf("making the mount at %s read-only: %w", target, err)
	}
	return nil
}

// Unmount removes the mount at target. A target that is not a mount point, or does not exist,
// is not an error, so the call can be repeated. A mount that is in use stays, and the error
// wraps unix.EBUSY.
func Unmount(target string) error {
	err := unix.Unmount(target, 0)
	if err == nil || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOENT) {
		return nil
	}
	return fmt.Errorf("unmounting %s: %w", target, err)
}
