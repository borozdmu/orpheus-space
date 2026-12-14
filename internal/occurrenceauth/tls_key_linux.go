//go:build linux

package occurrenceauth

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// A production service can consume an operator-owned, read-only key using its
// dedicated primary GID. Extended ACLs would broaden that trust boundary.
func protectedTLSKey(f *os.File, info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !tlsKeyOwnerMode(stat.Uid, stat.Gid, info.Mode().Perm(), uint32(os.Geteuid()), uint32(os.Getegid())) {
		return false
	}
	_, err := unix.Fgetxattr(int(f.Fd()), "system.posix_acl_access", nil)
	return errors.Is(err, unix.ENODATA) || errors.Is(err, unix.ENOTSUP)
}
