//go:build !linux

package occurrenceauth

import "os"

// Linux is the service deployment target. Other Unix systems accept the
// owner-only form for local development, never a group-readable private key.
func protectedTLSKey(_ *os.File, info os.FileInfo) bool {
	return ownerOnlyCredential(info)
}
