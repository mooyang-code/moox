package fsutil

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

func isFilesystemRoot(clean string) bool {
	if clean == string(filepath.Separator) {
		return true
	}
	vol := filepath.VolumeName(clean)
	return vol != "" && clean == vol+string(filepath.Separator)
}

func isPhysicalWindowsDir(name, physical string) bool {
	if !strings.EqualFold(filepath.VolumeName(name), filepath.VolumeName(physical)) {
		return false
	}
	nameInfo, err := os.Lstat(name)
	if err != nil || !nameInfo.IsDir() || nameInfo.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return false
	}
	physInfo, err := os.Lstat(physical)
	if err != nil || !physInfo.IsDir() || !os.SameFile(nameInfo, physInfo) {
		return false
	}
	cur := name
	for {
		fi, err := os.Lstat(cur)
		if err != nil || !fi.IsDir() || fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return false
		}
		if isFilesystemRoot(cur) {
			return true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return true
		}
		cur = parent
	}
}

// VerifyNoSymlinkAncestors 校验已存在的祖先目录路径中不含符号链接或 Windows Junction（不要求该公共祖先归属当前用户，如 /private/tmp）。
func VerifyNoSymlinkAncestors(name string) error {
	clean := filepath.Clean(name)
	if clean == "" || !filepath.IsAbs(clean) || strings.ContainsAny(clean, "\x00\r\n") {
		return errors.New("private material requires an absolute clean directory")
	}
	if isFilesystemRoot(clean) {
		return nil
	}
	physical, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return fmt.Errorf("private material directory must be physical: %s 不存在或无法解析", clean)
	}
	if physical != clean {
		if runtime.GOOS == "windows" && isPhysicalWindowsDir(clean, physical) {
			return nil
		}
		return fmt.Errorf("private material directory must be physical: %s 的路径里有符号链接，请改用它的实际路径 %s", clean, physical)
	}
	return nil
}

func OpenPhysicalRoot(name string, private bool) (*os.Root, error) {
	if name == "" || !filepath.IsAbs(name) || filepath.Clean(name) != name || isFilesystemRoot(name) || strings.ContainsAny(name, "\x00\r\n") {
		return nil, errors.New("private material requires an absolute clean directory")
	}
	physical, err := filepath.EvalSymlinks(name)
	if err != nil {
		return nil, fmt.Errorf("private material directory must be physical: %s 不存在或无法解析", name)
	}
	target := name
	if physical != name {
		// Windows 的 filepath.EvalSymlinks 会规范化盘符大小写、目录大小写并展开 8.3 短文件名（如 RUNNER~1）；
		// 逐级 Lstat 确认无任何符号链接或 Junction 且指向同一目录时，采用规范物理路径打开。
		if runtime.GOOS == "windows" && isPhysicalWindowsDir(name, physical) {
			target = physical
		} else {
			return nil, fmt.Errorf("private material directory must be physical: %s 的路径里有符号链接，请改用它的实际路径 %s", name, physical)
		}
	}
	info, err := os.Lstat(target)
	if err != nil || !info.IsDir() || !Owned(info) || (runtime.GOOS != "windows" && (info.Mode().Perm()&0o022 != 0 || (private && info.Mode().Perm() != 0o700))) {
		return nil, fmt.Errorf("private material directory ownership or permissions are invalid: %s 要属于当前用户且不能被其他人写入，私有目录权限必须是 700（chmod 700 %s）", name, name)
	}
	root, err := os.OpenRoot(target)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		root.Close()
		return nil, errors.New("private material directory changed while opening")
	}
	return root, nil
}

func ReadPrivate(root *os.Root, name string, max int64) ([]byte, error) {
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || !Owned(info) || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) || info.Size() <= 0 || info.Size() > max {
		return nil, errors.New("private material must be a bounded owned regular 0600 file")
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, errors.New("private material changed while opening")
	}
	raw, err := io.ReadAll(io.LimitReader(file, max+1))
	if err != nil || int64(len(raw)) != info.Size() || int64(len(raw)) > max {
		return nil, errors.New("private material is unreadable or changed while reading")
	}
	return raw, nil
}
