package bundle

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

const (
	// BundleCacheDirEnv 允许覆盖自动拉取 moox-bundle 的本地缓存目录。
	BundleCacheDirEnv = "MOOX_BUNDLE_CACHE_DIR"
	// BundleBaseURLEnv 允许覆盖 moox-bundle 下载镜像基准 URL（不带尾部斜杠，目录内含归档包与 SHA256SUMS）。
	BundleBaseURLEnv = "MOOX_BUNDLE_BASE_URL"
	// BundleNoDownloadEnv 设为 1 时禁止自动联网下载 moox-bundle。
	BundleNoDownloadEnv = "MOOX_BUNDLE_NO_DOWNLOAD"

	cliDownloadBaseURLEnv = "MOOX_CLI_DOWNLOAD_BASE_URL"
	cliDownloadSourceEnv  = "MOOX_CLI_DOWNLOAD_SOURCE"
	cliNoDownloadEnv      = "MOOX_CLI_NO_DOWNLOAD"

	maxChecksumBytes      = 1 << 20
	maxManifestBytes      = 16 << 20
	maxArchiveBytes       = 256 << 20
	maxBundleExtractBytes = 512 << 20
	maxBundleEntries      = 50000
	bundleLockPollEvery   = 50 * time.Millisecond
)

// IsReleaseVersion 判断版本号是否为正式发布版本（vX.Y.Z）。
func IsReleaseVersion(version string) bool {
	return releasePattern.MatchString(strings.TrimSpace(version))
}

// ArchiveName 返回指定发布版本的部署产物包附件文件名。
func ArchiveName(release string) string {
	return fmt.Sprintf("moox-bundle_%s_linux_amd64.tar.gz", release)
}

// DefaultDownloadSources 返回 moox-bundle 的下载源列表（不含文件名，末尾无斜杠）。
// 优先使用自定义镜像环境变量，其次按 MOOX_CLI_DOWNLOAD_SOURCE 决定 CNB 与 GitHub 顺序（默认 CNB 优先、失败回退 GitHub）。
func DefaultDownloadSources(release string) []string {
	for _, key := range []string{BundleBaseURLEnv, cliDownloadBaseURLEnv} {
		if base := strings.TrimRight(strings.TrimSpace(os.Getenv(key)), "/"); base != "" {
			return []string{base}
		}
	}
	cnb := "https://cnb.cool/mooyang-code/moox/-/releases/download/" + release
	github := "https://github.com/mooyang-code/moox/releases/download/" + release
	if strings.EqualFold(strings.TrimSpace(os.Getenv(cliDownloadSourceEnv)), "github") {
		return []string{github, cnb}
	}
	return []string{cnb, github}
}

// DefaultCacheDir 返回本机 moox-bundle 缓存根目录（默认 <UserCacheDir>/moox/bundles）。
func DefaultCacheDir() (string, error) {
	if configured := strings.TrimSpace(os.Getenv(BundleCacheDirEnv)); configured != "" {
		return filepath.Abs(configured)
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "moox", "bundles"), nil
}

// EnsureOptions 控制一次 moox-bundle 自动缓存解析。
type EnsureOptions struct {
	Release       string
	CatalogSHA256 string
	CacheDir      string
	Sources       []string
	NoDownload    bool
	HTTPClient    *http.Client
	Log           io.Writer
}

// EnsureCached 确保本机缓存中存在与 Release、CatalogSHA256 完全匹配且文件完整的 moox-bundle，
// 缺失或校验失败时从 CNB/GitHub 下载 SHA256SUMS 与产物包、校验摘要并原子落盘，返回解压后的根目录与清单。
func EnsureCached(ctx context.Context, opts EnsureOptions) (root string, manifest Manifest, downloaded bool, err error) {
	release := strings.TrimSpace(opts.Release)
	if !IsReleaseVersion(release) {
		return "", Manifest{}, false, fmt.Errorf("bundle_version_mismatch: 版本号 %q 不是正式发布版本，无法自动拉取产物包", opts.Release)
	}
	catalogDigest := strings.TrimSpace(opts.CatalogSHA256)
	if catalogDigest == "" {
		catalogDigest = CatalogSHA256()
	}
	cacheBase := strings.TrimSpace(opts.CacheDir)
	if cacheBase == "" {
		cacheBase, err = DefaultCacheDir()
		if err != nil {
			return "", Manifest{}, false, fmt.Errorf("无法定位本机产物包缓存目录：%w", err)
		}
	} else {
		cacheBase, err = filepath.Abs(cacheBase)
		if err != nil {
			return "", Manifest{}, false, err
		}
	}

	finalDir := filepath.Join(cacheBase, release)
	if info, statErr := os.Stat(cacheBase); statErr == nil && info.IsDir() {
		releaseReadLock, lockErr := acquireBundleLock(ctx, cacheBase, release, false)
		if lockErr == nil {
			cached, ok := validateCachedBundle(finalDir, release, catalogDigest)
			releaseReadLock()
			if ok {
				return finalDir, cached, false, nil
			}
		} else if errors.Is(lockErr, context.Canceled) || errors.Is(lockErr, context.DeadlineExceeded) {
			return "", Manifest{}, false, lockErr
		} else if cached, ok := validateCachedBundle(finalDir, release, catalogDigest); ok {
			// 只读挂载缓存目录无法建锁文件时，允许直接只读命中完好缓存。
			return finalDir, cached, false, nil
		}
	}

	noDownload := opts.NoDownload ||
		strings.TrimSpace(os.Getenv(BundleNoDownloadEnv)) == "1" ||
		strings.TrimSpace(os.Getenv(cliNoDownloadEnv)) == "1"
	if noDownload {
		return "", Manifest{}, false, fmt.Errorf("bundle_missing: 本机缓存 %s 中没有可用的发布产物包 %s，且已禁用自动下载（请传 --source-dir 指向解压后的 moox-%s 目录，或取消 MOOX_CLI_NO_DOWNLOAD / MOOX_BUNDLE_NO_DOWNLOAD）", finalDir, release, release)
	}

	if err := os.MkdirAll(cacheBase, 0o700); err != nil {
		return "", Manifest{}, false, fmt.Errorf("创建产物包缓存目录 %s 失败：%w", cacheBase, err)
	}
	releaseLock, err := acquireBundleLock(ctx, cacheBase, release, true)
	if err != nil {
		return "", Manifest{}, false, err
	}
	defer releaseLock()

	// 持排他锁后二次检查缓存，避免并发进程重复下载或互相替换刚落盘的有效缓存。
	if cached, ok := validateCachedBundle(finalDir, release, catalogDigest); ok {
		return finalDir, cached, false, nil
	}

	stageDir, err := os.MkdirTemp(cacheBase, ".bundle-stage-"+release+"-*")
	if err != nil {
		return "", Manifest{}, false, fmt.Errorf("创建产物包暂存目录失败：%w", err)
	}
	defer os.RemoveAll(stageDir)

	sources := opts.Sources
	if len(sources) == 0 {
		sources = DefaultDownloadSources(release)
	}
	cleanedSources := make([]string, 0, len(sources))
	for _, source := range sources {
		if baseURL := strings.TrimRight(strings.TrimSpace(source), "/"); baseURL != "" {
			cleanedSources = append(cleanedSources, baseURL)
		}
	}
	if len(cleanedSources) == 0 {
		return "", Manifest{}, false, fmt.Errorf("download_failed: 未配置有效的产物包下载源（可传 --source-dir 指定已解压的产物包目录）")
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Minute}
	}

	archiveName := ArchiveName(release)
	archivePath := filepath.Join(stageDir, archiveName)
	logf := func(format string, args ...any) {
		if opts.Log != nil {
			fmt.Fprintf(opts.Log, format+"\n", args...)
		}
	}

	var lastErr error
	fetched := false
	for _, baseURL := range cleanedSources {
		logf("自动拉取发布产物包 %s（%s）...", release, baseURL)
		if err := fetchVerifiedBundleArchive(ctx, client, baseURL, archiveName, archivePath); err != nil {
			lastErr = err
			logf("从 %s 拉取产物包失败：%v", baseURL, err)
			continue
		}
		fetched = true
		break
	}
	if !fetched {
		return "", Manifest{}, false, fmt.Errorf("download_failed: 自动下载发布产物包 %s 失败（可传 --source-dir 指定已解压的产物包目录）：%w", archiveName, lastErr)
	}

	extractDir := filepath.Join(stageDir, "unpacked")
	if err := os.MkdirAll(extractDir, 0o755); err != nil {
		return "", Manifest{}, false, err
	}
	if err := extractBundleArchive(archivePath, release, extractDir); err != nil {
		return "", Manifest{}, false, fmt.Errorf("bundle_invalid: 解压发布产物包 %s 失败：%w", archiveName, err)
	}
	extractedManifest, err := verifyBundleDirectory(extractDir, release, catalogDigest)
	if err != nil {
		return "", Manifest{}, false, err
	}

	if err := publishBundleDir(cacheBase, extractDir, finalDir, release); err != nil {
		return "", Manifest{}, false, err
	}
	// 如果并发进程先落盘成功，重新读取最终目录清单确保一致。
	finalManifest, ok := validateCachedBundle(finalDir, release, catalogDigest)
	if !ok {
		return "", Manifest{}, false, fmt.Errorf("bundle_invalid: 产物包 %s 写入缓存后校验失败", release)
	}
	logf("已准备发布产物包 %s（缓存于 %s）", release, finalDir)
	_ = extractedManifest
	return finalDir, finalManifest, true, nil
}

func validateCachedBundle(dir, release, catalogDigest string) (Manifest, bool) {
	manifest, err := verifyBundleDirectory(dir, release, catalogDigest)
	if err != nil {
		return Manifest{}, false
	}
	return manifest, true
}

func verifyBundleDirectory(dir, release, catalogDigest string) (Manifest, error) {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return Manifest{}, fmt.Errorf("bundle_invalid: 产物包目录 %s 不可用", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return Manifest{}, fmt.Errorf("bundle_invalid: 产物包目录 %s 不可用：%w", dir, err)
	}
	defer root.Close()

	manifestInfo, err := root.Lstat(ManifestName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Manifest{}, fmt.Errorf("bundle_invalid: %s 下缺少 %s", dir, ManifestName)
		}
		return Manifest{}, fmt.Errorf("bundle_invalid: 读取 %s 失败：%w", ManifestName, err)
	}
	if !manifestInfo.Mode().IsRegular() {
		return Manifest{}, fmt.Errorf("bundle_invalid: %s 必须是普通文件", ManifestName)
	}
	manifestFile, err := root.Open(ManifestName)
	if err != nil {
		return Manifest{}, err
	}
	raw, readErr := io.ReadAll(io.LimitReader(manifestFile, maxManifestBytes+1))
	_ = manifestFile.Close()
	if readErr != nil {
		return Manifest{}, readErr
	}
	if len(raw) > maxManifestBytes {
		return Manifest{}, fmt.Errorf("bundle_invalid: %s 超过大小上限", ManifestName)
	}
	manifest, err := parseManifest(raw)
	if err != nil {
		return Manifest{}, err
	}
	if catalogDigest != "" && manifest.CatalogSHA256 != catalogDigest {
		return Manifest{}, fmt.Errorf("bundle_version_mismatch: 产物包 %s 缺少或服务目录摘要不一致，换成同一版本的 CLI", manifest.Release)
	}
	if err := manifest.CheckCLI(release, catalogDigest); err != nil {
		return Manifest{}, err
	}
	for _, rel := range manifest.Files {
		fileInfo, statErr := root.Lstat(filepath.FromSlash(rel))
		if statErr != nil || !fileInfo.Mode().IsRegular() {
			return Manifest{}, fmt.Errorf("bundle_incomplete: 产物包缺少文件 %s", rel)
		}
	}
	return manifest, nil
}

func parseManifest(raw []byte) (Manifest, error) {
	var manifest Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return manifest, fmt.Errorf("产物包清单无法解析: %w", err)
	}
	if manifest.Version != ManifestVersion {
		return manifest, fmt.Errorf("bundle_version_mismatch: 产物包清单是 version %d，这个 moox-cli 只认按组件出包的 version %d：换成同一版本的 moox-cli 与产物包", manifest.Version, ManifestVersion)
	}
	if manifest.Release == "" || !commitPattern.MatchString(manifest.Commit) || len(manifest.Components) == 0 || len(manifest.Files) == 0 {
		return manifest, errors.New("产物包清单不完整")
	}
	for id, artifact := range manifest.Components {
		if err := artifact.validate(true); err != nil {
			return manifest, fmt.Errorf("产物包清单里组件 %s 的包无效：%w", id, err)
		}
	}
	for _, name := range manifest.Files {
		if !validPath(name) {
			return manifest, fmt.Errorf("产物包清单里有非法路径 %q", name)
		}
	}
	return manifest, nil
}

func acquireBundleLock(ctx context.Context, cacheBase, release string, exclusive bool) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(cacheBase, ".bundle-lock-"+release)
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("打开产物包缓存锁 %s 失败：%w", lockPath, err)
	}
	for {
		if err := ctx.Err(); err != nil {
			_ = file.Close()
			return nil, err
		}
		locked, lockErr := tryLockFile(file, exclusive)
		if lockErr != nil {
			_ = file.Close()
			return nil, fmt.Errorf("获取产物包缓存锁 %s 失败：%w", lockPath, lockErr)
		}
		if locked {
			return func() {
				_ = unlockFile(file)
				_ = file.Close()
			}, nil
		}
		timer := time.NewTimer(bundleLockPollEvery)
		select {
		case <-ctx.Done():
			timer.Stop()
			_ = file.Close()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func publishBundleDir(cacheBase, extractDir, finalDir, release string) error {
	if err := os.Rename(extractDir, finalDir); err == nil {
		return nil
	}
	// 旧缓存损坏或不匹配：用带随机熵的同级临时名移走再替换，兼容 Windows 不允许 Rename 覆盖已有目录且避免时钟粒度碰撞。
	staleDir := filepath.Join(cacheBase, fmt.Sprintf(".bundle-stale-%s-%s", release, rand.Text()))
	if err := os.Rename(finalDir, staleDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("替换损坏的产物包缓存 %s 失败：%w", finalDir, err)
	}
	defer os.RemoveAll(staleDir)
	if err := os.Rename(extractDir, finalDir); err != nil {
		return fmt.Errorf("写入产物包缓存 %s 失败：%w", finalDir, err)
	}
	return nil
}

func fetchVerifiedBundleArchive(ctx context.Context, client *http.Client, baseURL, archiveName, destPath string) error {
	expectedDigest, err := fetchExpectedSHA256(ctx, client, baseURL+"/SHA256SUMS", archiveName)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/"+archiveName, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("下载 %s 返回 HTTP %d", archiveName, resp.StatusCode)
	}
	out, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(out, hasher), io.LimitReader(resp.Body, maxArchiveBytes+1))
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(destPath)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(destPath)
		return closeErr
	}
	if written > maxArchiveBytes {
		_ = os.Remove(destPath)
		return fmt.Errorf("%s 超过大小上限", archiveName)
	}
	actualDigest := hex.EncodeToString(hasher.Sum(nil))
	if actualDigest != expectedDigest {
		_ = os.Remove(destPath)
		return fmt.Errorf("%s SHA-256 校验不一致（期望 %s，实际 %s）", archiveName, expectedDigest, actualDigest)
	}
	return nil
}

func fetchExpectedSHA256(ctx context.Context, client *http.Client, url, targetFile string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("下载 SHA256SUMS 返回 HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxChecksumBytes+1))
	if err != nil {
		return "", err
	}
	if len(raw) > maxChecksumBytes {
		return "", errors.New("SHA256SUMS 超过大小上限")
	}
	return parseSHA256Sums(string(raw), targetFile)
}

func parseSHA256Sums(content, targetFile string) (string, error) {
	scanner := bufio.NewScanner(strings.NewReader(content))
	for scanner.Scan() {
		line := strings.TrimSpace(strings.TrimSuffix(scanner.Text(), "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		digest := strings.ToLower(fields[0])
		name := strings.TrimPrefix(fields[1], "*")
		name = strings.TrimPrefix(name, "./")
		if name == targetFile {
			if !digestPattern.MatchString(digest) {
				return "", fmt.Errorf("SHA256SUMS 中 %s 的摘要格式无效", targetFile)
			}
			return digest, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("SHA256SUMS 中未找到 %s", targetFile)
}

func extractBundleArchive(archivePath, release, destDir string) error {
	file, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer file.Close()

	gz, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	defer gz.Close()

	root, err := os.OpenRoot(destDir)
	if err != nil {
		return err
	}
	defer root.Close()

	expectedTop := "moox-" + release
	tr := tar.NewReader(gz)
	var totalBytes int64
	entries := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		entries++
		if entries > maxBundleEntries {
			return errors.New("产物包条目数超过上限")
		}
		rel, skip, err := normalizeBundleTarPath(hdr.Name, expectedTop)
		if err != nil {
			return err
		}
		if skip {
			if hdr.Typeflag != tar.TypeDir || hdr.Size != 0 {
				return fmt.Errorf("产物包根条目 %q 类型或大小非法（type=%q size=%d）", hdr.Name, hdr.Typeflag, hdr.Size)
			}
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(filepath.FromSlash(rel), 0o755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if hdr.Size < 0 || hdr.Size > maxBundleExtractBytes-totalBytes {
				return errors.New("产物包解压体积超过上限")
			}
			if parent := path.Dir(rel); parent != "." && parent != "" {
				if err := root.MkdirAll(filepath.FromSlash(parent), 0o755); err != nil {
					return err
				}
			}
			mode := os.FileMode(0o644)
			if hdr.Mode&0o111 != 0 {
				mode = 0o755
			}
			if err := writeTarFileInRoot(root, rel, tr, hdr.Size, mode); err != nil {
				return err
			}
			totalBytes += hdr.Size
		default:
			return fmt.Errorf("产物包包含不支持的条目类型 %q (%s)", hdr.Typeflag, hdr.Name)
		}
	}
	return nil
}

func normalizeBundleTarPath(rawName, expectedTop string) (rel string, skip bool, err error) {
	if rawName == "" || strings.ContainsAny(rawName, "\\\x00\r\n") {
		return "", false, fmt.Errorf("产物包包含非法路径 %q", rawName)
	}
	trimmed := strings.TrimPrefix(rawName, "./")
	if trimmed == "" && rawName != "./" {
		return "", false, fmt.Errorf("产物包包含非法路径 %q", rawName)
	}
	if strings.HasPrefix(trimmed, "/") {
		return "", false, fmt.Errorf("产物包包含绝对路径 %q", rawName)
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." || cleaned == expectedTop {
		return "", true, nil
	}
	prefix := expectedTop + "/"
	if !strings.HasPrefix(cleaned, prefix) {
		return "", false, fmt.Errorf("产物包条目 %q 不在顶层目录 %s 下", rawName, expectedTop)
	}
	rel = strings.TrimPrefix(cleaned, prefix)
	if !validPath(rel) {
		return "", false, fmt.Errorf("产物包包含非法相对路径 %q", rawName)
	}
	return rel, false, nil
}

func writeTarFileInRoot(root *os.Root, rel string, r io.Reader, size int64, mode os.FileMode) error {
	out, err := root.OpenFile(filepath.FromSlash(rel), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	n, copyErr := io.Copy(out, io.LimitReader(r, size+1))
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if n != size {
		return fmt.Errorf("产物包条目 %s 实际读取字节数 %d 与头声明 %d 不一致", rel, n, size)
	}
	return nil
}
