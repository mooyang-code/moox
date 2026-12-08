//go:build !linux && !darwin && !windows

package fsutil

import (
	"errors"
	"os"
)

func Owned(os.FileInfo) bool { return false }

func RenameExclusive(*os.File, string, string) error {
	return errors.New("atomic deployment extraction requires Linux, macOS, or Windows")
}

func renameExclusiveInRoot(*os.Root, string, string, string) error {
	return errors.New("atomic deployment extraction requires Linux, macOS, or Windows")
}
