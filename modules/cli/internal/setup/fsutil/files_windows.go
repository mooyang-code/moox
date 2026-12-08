//go:build windows

package fsutil

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func Owned(info os.FileInfo) bool { return info != nil }

func RenameExclusive(*os.File, string, string) error {
	return errors.New("use renameExclusiveInRoot on Windows")
}

func renameExclusiveInRoot(root *os.Root, directory, old, next string) error {
	dirPath := filepath.Join(root.Name(), filepath.FromSlash(directory))
	fromPtr, err := windows.UTF16PtrFromString(filepath.Join(dirPath, old))
	if err != nil {
		return err
	}
	toPtr, err := windows.UTF16PtrFromString(filepath.Join(dirPath, next))
	if err != nil {
		return err
	}
	return windows.MoveFileEx(fromPtr, toPtr, 0)
}
