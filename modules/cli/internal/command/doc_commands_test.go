package command

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	// 命令词允许使用 `|` 表示同级子命令简写，例如 `metadata apply|import`、`trade blocked list|unblock`。
	cliCommandPattern = regexp.MustCompile(`moox-cli((?: +[a-z][a-z0-9-]*(?:\|[a-z][a-z0-9-]*)*)+)`)
	// skill 是照着执行的，常省略 moox-cli，只写反引号里的命令，比如 `setup verify`、`secret list|show`。
	inlineCodePattern = regexp.MustCompile("`([^`\n]+)`")
	// 反引号内匹配前缀命令段（含可选的 ` | ` 同父命令多组简写，例如 `archive overview | runs list|get`）。
	quotedCommandHeadPattern = regexp.MustCompile(`^(?:\./bin/)?(?:moox-cli +)?([a-z][a-z0-9-]*(?:\|[a-z][a-z0-9-]*)*(?: +[a-z][a-z0-9-]*(?:\|[a-z][a-z0-9-]*)*)+(?: +\| +[a-z][a-z0-9-]*(?:\|[a-z][a-z0-9-]*)*(?: +[a-z][a-z0-9-]*(?:\|[a-z][a-z0-9-]*)*)*)*)(?:$| +)`)
	// skill 里引用的日志原文，开头碰巧和命令同名。
	quotedLogLines = []string{"monitor deployment sync updated", "storage view"}
	// 英文句子里 moox-cli 后面跟的普通单词。
	cliProseWords = []string{"and", "command", "starts"}
	// 除这些后缀外的文件不含用户要敲的命令。
	documentedSuffixes = []string{".md", ".go", ".sh", ".py", ".yaml", ".yml", ".vue", ".ts"}
)

// unknownCommands 沿命令树往下走，展开 `a|b` 竖线简写并返回所有不存在的子命令路径；
// 走到叶子命令（没有子命令）后，后续词视为参数或参数枚举（如 `console open paper|testnet`），不再检查。
func unknownCommands(root *cobra.Command, words []string) []string {
	var missing []string
	var walk func(current *cobra.Command, prefix []string, rest []string)
	walk = func(current *cobra.Command, prefix []string, rest []string) {
		if len(rest) == 0 || !current.HasSubCommands() {
			return
		}
		for _, branch := range strings.Split(rest[0], "|") {
			if branch == "" {
				continue
			}
			var next *cobra.Command
			for _, child := range current.Commands() {
				if child.Name() == branch || child.HasAlias(branch) {
					next = child
					break
				}
			}
			nextPrefix := append(append([]string(nil), prefix...), branch)
			if next == nil {
				missing = append(missing, strings.Join(nextPrefix, " "))
				continue
			}
			walk(next, nextPrefix, rest[1:])
		}
	}
	walk(root, nil, words)
	return missing
}

// expandPipeGroups 处理反引号中以 ` | ` 分隔的同父命令多组简写，
// 例如 `archive overview | runs list|get | partitions list|get` 展开为
// ["archive overview", "archive runs list|get", "archive partitions list|get"]。
func expandPipeGroups(expr string) [][]string {
	parts := strings.Split(expr, " | ")
	first := strings.Fields(parts[0])
	if len(first) == 0 {
		return nil
	}
	groups := [][]string{first}
	parent := first[0]
	for _, part := range parts[1:] {
		words := strings.Fields(part)
		if len(words) == 0 {
			continue
		}
		if findChild(rootCmd, words[0]) != nil {
			groups = append(groups, words)
		} else {
			groups = append(groups, append([]string{parent}, words...))
		}
	}
	return groups
}

// skill、文档和报错提示是用户排障时照着敲的，里面的命令（含 `a|b` 竖线简写）必须真实存在。
func TestDocumentedCommandsExist(t *testing.T) {
	mountCommands(rootCmd)
	repository, err := filepath.Abs("../../../..")
	require.NoError(t, err)
	checked := 0
	type docMatch struct {
		expr  string
		prose bool
	}
	scan := func(path string) {
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		text := string(raw)
		var matches []docMatch
		for _, match := range cliCommandPattern.FindAllStringSubmatch(text, -1) {
			matches = append(matches, docMatch{
				expr:  strings.TrimSpace(match[1]),
				prose: !strings.HasSuffix(path, ".md"),
			})
		}
		if strings.HasSuffix(path, ".md") && strings.HasPrefix(path, filepath.Join(repository, "skills")) {
			for _, line := range strings.Split(text, "\n") {
				for _, code := range inlineCodePattern.FindAllStringSubmatch(line, -1) {
					head := quotedCommandHeadPattern.FindStringSubmatch(strings.TrimSpace(code[1]))
					if head == nil {
						continue
					}
					matches = append(matches, docMatch{
						expr:  strings.TrimSpace(head[1]),
						prose: true,
					})
				}
			}
		}
		for _, match := range matches {
			checked++
			if slices.ContainsFunc(quotedLogLines, func(line string) bool { return strings.HasPrefix(match.expr, line) }) {
				continue
			}
			for _, words := range expandPipeGroups(match.expr) {
				if len(words) == 0 {
					continue
				}
				firstBranches := strings.Split(words[0], "|")
				// 代码注释和反引号里的第一个词可能是普通文字，只有 Markdown 里 moox-cli 后面的词要求是命令。
				if slices.Contains(cliProseWords, words[0]) || (match.prose && findChild(rootCmd, firstBranches[0]) == nil) {
					continue
				}
				if last := len(words) - 1; strings.HasSuffix(words[last], "-") {
					words = words[:last]
				}
				for _, bad := range unknownCommands(rootCmd, words) {
					relative, _ := filepath.Rel(repository, path)
					assert.Failf(t, "命令不存在", "%s: moox-cli %s（不存在子命令：%s）", relative, match.expr, bad)
				}
			}
		}
	}
	for _, dir := range []string{"skills", "docs", "modules", "scripts", "web/src"} {
		require.NoError(t, filepath.WalkDir(filepath.Join(repository, dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				if name := entry.Name(); name == "node_modules" || name == "计划" || name == "审查" || name == "test" || name == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			test := strings.HasSuffix(path, "_test.go") || strings.HasSuffix(path, "_test.sh") || strings.Contains(path, ".test.") || strings.Contains(path, ".spec.")
			if !test && slices.ContainsFunc(documentedSuffixes, func(suffix string) bool { return strings.HasSuffix(path, suffix) }) {
				scan(path)
			}
			return nil
		}))
	}
	scan(filepath.Join(repository, "README.md"))
	assert.Greater(t, checked, 50)
}

func TestUnknownCommandsExpandsPipeShorthand(t *testing.T) {
	mountCommands(rootCmd)
	assert.Empty(t, unknownCommands(rootCmd, []string{"trade", "blocked", "list|unblock"}))
	assert.Empty(t, unknownCommands(rootCmd, []string{"host", "gateway", "routes|check-config|health"}))
	assert.Empty(t, unknownCommands(rootCmd, []string{"console", "open", "paper|testnet|trade"}))
	assert.Equal(t, []string{"metadata import"}, unknownCommands(rootCmd, []string{"metadata", "apply|import"}))
	assert.Equal(t, []string{"secret edit"}, unknownCommands(rootCmd, []string{"secret", "list|show|edit"}))
}
