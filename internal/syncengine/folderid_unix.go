//go:build unix

package syncengine

import (
	"os"
	"syscall"
)

// folderIDOf returns nil if the system does not tell.
func folderIDOf(info os.FileInfo) *folderID {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	return &folderID{Device: uint64(stat.Dev), Inode: uint64(stat.Ino)}
}
