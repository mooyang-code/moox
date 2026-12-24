package report

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

var (
	declaredKind  = regexp.MustCompile(`\{Kind: (\w+), Name: "[^"]+", Severity: report\.Attention(Critical|Warning)\}`)
	kindConstant  = regexp.MustCompile(`(?m)^\s*(?:const\s+)?(\w+)\s*=\s*"([a-z0-9_]+)"`)
	manualRow     = regexp.MustCompile("(?m)^\\| `([a-z0-9_]+)` \\| (critical|warning) \\|")
	manualTotal   = regexp.MustCompile(`全量 (\d+) 个模块关注项`)
	manualSection = regexp.MustCompile("(?m)^### \\d+\\. .*?（(\\d+) 项")
)

// 各模块代码里声明的关注项种类与级别，要和排查手册的表格逐行一致；手册里写的总数与各节个数也要对得上。
func TestAttentionKindsMatchManual(t *testing.T) {
	root := filepath.Join("..", "..")
	declared := map[string]string{}
	require.NoError(t, filepath.WalkDir(filepath.Join(root, "modules"), func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		kinds := declaredKind.FindAllStringSubmatch(string(source), -1)
		if len(kinds) == 0 {
			return nil
		}
		// 种类的常量和声明在同一个包里。
		constants := map[string]string{}
		files, err := filepath.Glob(filepath.Join(filepath.Dir(path), "*.go"))
		if err != nil {
			return err
		}
		for _, file := range files {
			content, err := os.ReadFile(file)
			if err != nil {
				return err
			}
			for _, constant := range kindConstant.FindAllStringSubmatch(string(content), -1) {
				constants[constant[1]] = constant[2]
			}
		}
		for _, kind := range kinds {
			value := constants[kind[1]]
			require.NotEmpty(t, value, "%s 里的种类 %s 找不到常量", path, kind[1])
			require.NotContains(t, declared, value, "种类 %s 重复声明", value)
			declared[value] = strings.ToLower(kind[2])
		}
		return nil
	}))
	require.NotEmpty(t, declared)

	content, err := os.ReadFile(filepath.Join(root, "skills", "moox", "references", "monitor-attention.md"))
	require.NoError(t, err)
	manual := map[string]string{}
	for _, row := range manualRow.FindAllStringSubmatch(string(content), -1) {
		require.NotContains(t, manual, row[1], "手册里 %s 写了两行", row[1])
		manual[row[1]] = row[2]
	}
	require.Equal(t, declared, manual, "代码里的声明与手册表格不一致")

	total := manualTotal.FindStringSubmatch(string(content))
	require.NotNil(t, total)
	require.Equal(t, fmt.Sprint(len(declared)), total[1], "手册标题里的总数")
	sum := 0
	for _, section := range manualSection.FindAllStringSubmatch(string(content), -1) {
		var count int
		_, err := fmt.Sscan(section[1], &count)
		require.NoError(t, err)
		sum += count
	}
	require.Equal(t, len(declared), sum, "手册各节写的个数之和")
}
