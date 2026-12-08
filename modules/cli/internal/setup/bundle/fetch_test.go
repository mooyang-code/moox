package bundle

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func buildTestBundleArchive(t *testing.T, release string, manifest Manifest, extraFiles map[string]string, rawEntries []struct {
	name     string
	typeflag byte
	body     string
}) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	top := "moox-" + release
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: top + "/", Typeflag: tar.TypeDir, Mode: 0o755}))

	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	require.NoError(t, err)
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: top + "/" + ManifestName, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(manifestBytes)),
	}))
	_, err = tw.Write(manifestBytes)
	require.NoError(t, err)

	for rel, content := range extraFiles {
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Name: top + "/" + rel, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(content)),
		}))
		_, err = tw.Write([]byte(content))
		require.NoError(t, err)
	}
	for _, entry := range rawEntries {
		hdr := &tar.Header{Name: entry.name, Typeflag: entry.typeflag, Mode: 0o644, Size: int64(len(entry.body))}
		if entry.typeflag == tar.TypeSymlink {
			hdr.Size = 0
			hdr.Linkname = entry.body
		}
		require.NoError(t, tw.WriteHeader(hdr))
		if entry.typeflag == tar.TypeReg {
			_, err = tw.Write([]byte(entry.body))
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

func validTestManifest(release string, files []string) Manifest {
	return Manifest{
		Version:       ManifestVersion,
		Release:       release,
		Commit:        strings.Repeat("a", 40),
		CatalogSHA256: CatalogSHA256(),
		Components: map[string]Artifact{
			"admin": {
				File:     fmt.Sprintf("moox-admin_%s_linux_amd64.tar.gz", release),
				SHA256:   strings.Repeat("b", 64),
				Size:     1024,
				Binaries: map[string]string{"moox-admin": strings.Repeat("c", 64)},
			},
		},
		Files: files,
	}
}

func TestEnsureCachedDownloadsVerifiesAndReusesCache(t *testing.T) {
	release := "v0.9.1"
	files := map[string]string{
		"config/setup/metadata.yaml":    "spaces: []\n",
		"modules/admin/config/app.yaml": "server: {}\n",
	}
	manifest := validTestManifest(release, []string{"config/setup/metadata.yaml", "modules/admin/config/app.yaml"})
	archiveBytes, archiveSHA := buildTestBundleArchive(t, release, manifest, files, nil)
	archiveName := ArchiveName(release)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/SHA256SUMS":
			_, _ = fmt.Fprintf(w, "%s  %s\n", archiveSHA, archiveName)
		case "/" + archiveName:
			_, _ = w.Write(archiveBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	cacheDir := t.TempDir()
	var logBuf bytes.Buffer
	root, gotManifest, downloaded, err := EnsureCached(context.Background(), EnsureOptions{
		Release:    release,
		CacheDir:   cacheDir,
		Sources:    []string{srv.URL},
		HTTPClient: srv.Client(),
		Log:        &logBuf,
	})
	require.NoError(t, err)
	require.True(t, downloaded)
	require.Equal(t, filepath.Join(cacheDir, release), root)
	require.Equal(t, release, gotManifest.Release)
	require.FileExists(t, filepath.Join(root, "config", "setup", "metadata.yaml"))
	require.Equal(t, int32(2), hits.Load())

	// 第二次命中缓存，不再请求网络。
	root2, gotManifest2, downloaded2, err := EnsureCached(context.Background(), EnsureOptions{
		Release:    release,
		CacheDir:   cacheDir,
		Sources:    []string{srv.URL},
		HTTPClient: srv.Client(),
	})
	require.NoError(t, err)
	require.False(t, downloaded2)
	require.Equal(t, root, root2)
	require.Equal(t, release, gotManifest2.Release)
	require.Equal(t, int32(2), hits.Load())

	// 缓存文件被删掉时自动识别残缺并重新拉取修复。
	require.NoError(t, os.Remove(filepath.Join(root, "config", "setup", "metadata.yaml")))
	root3, _, downloaded3, err := EnsureCached(context.Background(), EnsureOptions{
		Release:    release,
		CacheDir:   cacheDir,
		Sources:    []string{srv.URL},
		HTTPClient: srv.Client(),
	})
	require.NoError(t, err)
	require.True(t, downloaded3)
	require.Equal(t, root, root3)
	require.FileExists(t, filepath.Join(root3, "config", "setup", "metadata.yaml"))
	require.Equal(t, int32(4), hits.Load())
}

func TestEnsureCachedFallsBackToSecondSourceOnChecksumMismatch(t *testing.T) {
	release := "v0.9.2"
	files := map[string]string{"config/setup/metadata.yaml": "spaces: []\n"}
	manifest := validTestManifest(release, []string{"config/setup/metadata.yaml"})
	archiveBytes, archiveSHA := buildTestBundleArchive(t, release, manifest, files, nil)
	archiveName := ArchiveName(release)

	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/SHA256SUMS":
			_, _ = fmt.Fprintf(w, "%s  %s\n", strings.Repeat("0", 64), archiveName)
		case "/" + archiveName:
			_, _ = w.Write(archiveBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(badSrv.Close)

	goodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/SHA256SUMS":
			_, _ = fmt.Fprintf(w, "%s *%s\r\n", archiveSHA, archiveName)
		case "/" + archiveName:
			_, _ = w.Write(archiveBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(goodSrv.Close)

	root, _, downloaded, err := EnsureCached(context.Background(), EnsureOptions{
		Release:    release,
		CacheDir:   t.TempDir(),
		Sources:    []string{badSrv.URL, goodSrv.URL},
		HTTPClient: goodSrv.Client(),
	})
	require.NoError(t, err)
	require.True(t, downloaded)
	require.FileExists(t, filepath.Join(root, "config", "setup", "metadata.yaml"))
}

func TestEnsureCachedRejectsSymlinkAndTraversalInArchive(t *testing.T) {
	release := "v0.9.3"
	manifest := validTestManifest(release, []string{"config/setup/metadata.yaml"})
	archiveName := ArchiveName(release)

	for name, badEntry := range map[string]struct {
		name     string
		typeflag byte
		body     string
	}{
		"symlink":   {name: "moox-" + release + "/evil", typeflag: tar.TypeSymlink, body: "/etc/passwd"},
		"traversal": {name: "moox-" + release + "/../escape.txt", typeflag: tar.TypeReg, body: "boom"},
		"outside":   {name: "other-dir/file.txt", typeflag: tar.TypeReg, body: "boom"},
	} {
		t.Run(name, func(t *testing.T) {
			raw, digest := buildTestBundleArchive(t, release, manifest, map[string]string{
				"config/setup/metadata.yaml": "spaces: []\n",
			}, []struct {
				name     string
				typeflag byte
				body     string
			}{badEntry})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/SHA256SUMS" {
					_, _ = fmt.Fprintf(w, "%s  %s\n", digest, archiveName)
					return
				}
				_, _ = w.Write(raw)
			}))
			t.Cleanup(srv.Close)

			_, _, _, err := EnsureCached(context.Background(), EnsureOptions{
				Release:    release,
				CacheDir:   t.TempDir(),
				Sources:    []string{srv.URL},
				HTTPClient: srv.Client(),
			})
			require.ErrorContains(t, err, "bundle_invalid")
		})
	}
}

func TestEnsureCachedRespectsNoDownload(t *testing.T) {
	_, _, _, err := EnsureCached(context.Background(), EnsureOptions{
		Release:    "v0.9.4",
		CacheDir:   t.TempDir(),
		NoDownload: true,
	})
	require.ErrorContains(t, err, "bundle_missing")
}

func TestEnsureCachedConcurrentCallsDownloadOnce(t *testing.T) {
	release := "v0.9.5"
	files := map[string]string{"config/setup/metadata.yaml": "spaces: []\n"}
	manifest := validTestManifest(release, []string{"config/setup/metadata.yaml"})
	archiveBytes, archiveSHA := buildTestBundleArchive(t, release, manifest, files, nil)
	archiveName := ArchiveName(release)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(30 * time.Millisecond)
		switch r.URL.Path {
		case "/SHA256SUMS":
			_, _ = fmt.Fprintf(w, "%s  %s\n", archiveSHA, archiveName)
		case "/" + archiveName:
			_, _ = w.Write(archiveBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	// 预先放一个损坏的旧缓存目录，验证多协程并发修复时只下载一次且互不踩踏。
	cacheDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, release), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(cacheDir, release, "broken.txt"), []byte("bad"), 0o644))

	const workers = 4
	var wg sync.WaitGroup
	errs := make([]error, workers)
	roots := make([]string, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			root, _, _, err := EnsureCached(context.Background(), EnsureOptions{
				Release:    release,
				CacheDir:   cacheDir,
				Sources:    []string{srv.URL},
				HTTPClient: srv.Client(),
			})
			roots[idx] = root
			errs[idx] = err
		}(i)
	}
	wg.Wait()
	for i := 0; i < workers; i++ {
		require.NoError(t, errs[i], "worker %d", i)
		require.Equal(t, filepath.Join(cacheDir, release), roots[i])
	}
	require.Equal(t, int32(2), hits.Load(), "并发拉取在锁保护下应只下载一次 SHA256SUMS 和归档包")
}

func TestEnsureCachedRejectsFileDirectoryConflict(t *testing.T) {
	release := "v0.9.6"
	manifest := validTestManifest(release, []string{"config/setup/metadata.yaml"})
	archiveName := ArchiveName(release)
	raw, digest := buildTestBundleArchive(t, release, manifest, map[string]string{
		"conflict": "i am a regular file",
	}, []struct {
		name     string
		typeflag byte
		body     string
	}{
		{name: "moox-" + release + "/conflict/sub", typeflag: tar.TypeDir},
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/SHA256SUMS" {
			_, _ = fmt.Fprintf(w, "%s  %s\n", digest, archiveName)
			return
		}
		_, _ = w.Write(raw)
	}))
	t.Cleanup(srv.Close)

	_, _, _, err := EnsureCached(context.Background(), EnsureOptions{
		Release:    release,
		CacheDir:   t.TempDir(),
		Sources:    []string{srv.URL},
		HTTPClient: srv.Client(),
	})
	require.ErrorContains(t, err, "bundle_invalid")
}

func TestAcquireBundleLockRespectsContextCancelAndReacquires(t *testing.T) {
	cacheDir := t.TempDir()
	release := "v0.9.7"

	unlock1, err := acquireBundleLock(context.Background(), cacheDir, release, true)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	_, err = acquireBundleLock(ctx, cacheDir, release, true)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	ctxRead, cancelRead := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancelRead()
	_, err = acquireBundleLock(ctxRead, cacheDir, release, false)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	unlock1()

	// 多个共享读锁可并发持有，且会阻塞排他写锁直到读锁释放。
	r1, err := acquireBundleLock(context.Background(), cacheDir, release, false)
	require.NoError(t, err)
	r2, err := acquireBundleLock(context.Background(), cacheDir, release, false)
	require.NoError(t, err)

	ctxWrite, cancelWrite := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancelWrite()
	_, err = acquireBundleLock(ctxWrite, cacheDir, release, true)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	r1()
	r2()

	unlock2, err := acquireBundleLock(context.Background(), cacheDir, release, true)
	require.NoError(t, err)
	unlock2()
}

func TestEnsureCachedRejectsNonDirRootEmptyCatalogAndBlankSources(t *testing.T) {
	release := "v0.9.8"
	archiveName := ArchiveName(release)

	// 1. 根条目不是目录（如普通文件或符号链接）必须被拒绝。
	manifest := validTestManifest(release, []string{"config/setup/metadata.yaml"})
	rawBadRoot, digestBadRoot := buildTestBundleArchive(t, release, manifest, map[string]string{
		"config/setup/metadata.yaml": "spaces: []\n",
	}, []struct {
		name     string
		typeflag byte
		body     string
	}{
		{name: "moox-" + release, typeflag: tar.TypeReg, body: "bomb"},
	})
	srvBadRoot := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/SHA256SUMS" {
			_, _ = fmt.Fprintf(w, "%s  %s\n", digestBadRoot, archiveName)
			return
		}
		_, _ = w.Write(rawBadRoot)
	}))
	t.Cleanup(srvBadRoot.Close)
	_, _, _, err := EnsureCached(context.Background(), EnsureOptions{
		Release:    release,
		CacheDir:   t.TempDir(),
		Sources:    []string{srvBadRoot.URL},
		HTTPClient: srvBadRoot.Client(),
	})
	require.ErrorContains(t, err, "bundle_invalid")

	// 2. 清单缺少 catalog_sha256 时不得绕过服务目录校验。
	emptyCatalogManifest := validTestManifest(release, []string{"config/setup/metadata.yaml"})
	emptyCatalogManifest.CatalogSHA256 = ""
	rawEmptyCat, digestEmptyCat := buildTestBundleArchive(t, release, emptyCatalogManifest, map[string]string{
		"config/setup/metadata.yaml": "spaces: []\n",
	}, nil)
	srvEmptyCat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/SHA256SUMS" {
			_, _ = fmt.Fprintf(w, "%s  %s\n", digestEmptyCat, archiveName)
			return
		}
		_, _ = w.Write(rawEmptyCat)
	}))
	t.Cleanup(srvEmptyCat.Close)
	_, _, _, err = EnsureCached(context.Background(), EnsureOptions{
		Release:    release,
		CacheDir:   t.TempDir(),
		Sources:    []string{srvEmptyCat.URL},
		HTTPClient: srvEmptyCat.Client(),
	})
	require.ErrorContains(t, err, "bundle_version_mismatch")

	// 3. 传入全空白/斜杠的 Sources 时报清晰错误，不输出 %!w(<nil>)。
	_, _, _, err = EnsureCached(context.Background(), EnsureOptions{
		Release:  release,
		CacheDir: t.TempDir(),
		Sources:  []string{"", "   ", "/"},
	})
	require.ErrorContains(t, err, "download_failed")
	require.NotContains(t, err.Error(), "%!w(")
}
