//go:build linux

package fsutil

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func Owned(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Getuid())
}

func RenameExclusive(directory *os.File, old, next string) error {
	return unix.Renameat2(int(directory.Fd()), old, int(directory.Fd()), next, unix.RENAME_NOREPLACE)
}

func renameExclusiveInRoot(root *os.Root, directory, old, next string) error {
	parent, err := root.Open(directory)
	if err != nil {
		return err
	}
	defer parent.Close()
	return RenameExclusive(parent, old, next)
}
