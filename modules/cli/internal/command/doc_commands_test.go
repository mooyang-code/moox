package command

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/mooyang-code/moox/packages/servicecatalog"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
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

var (
	// 匹配单段命令里的 moox-cli / "$MOOX_CLI" / "${MOOX_CLI}" / "${moox_cli}" / "$BIN" / "$CLI" / run_moox 调用起点（支持裸 VAR=val 与 env 前缀）。
	skillCLIInvokePattern = regexp.MustCompile(`^(?:\(\s*)?(?:!\s+)?(?:(?:if|while|elif)\s+)?(?:[A-Za-z_][A-Za-z0-9_]*=(?:"[^"]*"|'[^']*'|\S+)\s+)*(?:env(?:\s+-[a-zA-Z]+(?:\s+\S+)?|\s+[A-Za-z_][A-Za-z0-9_]*=(?:"[^"]*"|'[^']*'|\S+))*\s+)?(?:\./bin/moox-cli|moox-cli|"\$\{?MOOX_CLI\}?"|\$\{?MOOX_CLI\}?|"\$\{?moox_cli\}?"|\$\{?moox_cli\}?|"\$\{?BIN\}?"|\$\{?BIN\}?|"\$\{?CLI\}?"|\$\{?CLI\}?|run_moox)\s+(.+)$`)
	// 匹配 PowerShell 代码块及 .ps1 脚本中的 `& $env:MOOX_CLI ...` / `& $env:BIN ...` 调用。
	skillPSInvokePattern = regexp.MustCompile(`(?:^|[;|]\s*)&\s+"?\$env:(?:MOOX_CLI|BIN)"?\s+(.+)$`)
	// 匹配 Python 脚本 subprocess 列表中的 `[args.moox_cli, "subcmd", "--flag", ...]`。
	pythonCLIListPattern  = regexp.MustCompile(`\[\s*(?:args\.moox_cli|moox_cli)\s*,([^\]]+)\]`)
	pythonQuotedStringPat = regexp.MustCompile(`"([^"]+)"|'([^']+)'`)
	numericArgPattern     = regexp.MustCompile(`^-[0-9]+(?:\.[0-9]+)?$`)

	// storage repair-view 启用了 DisableFlagParsing 透传给远端 moox-storage-cli，这里按 storage.go + repair_view.go 真值表显式校验。
	storageRepairViewFlags = map[string]bool{
		"file":         false,
		"host":         false,
		"operator-dir": false,
		"space-id":     false,
		"dataset-id":   false,
		"storage-conf": false,
		"view-conf":    false,
		"timeout":      false,
		"yes":          true,
		"dry-run":      true,
		"restart":      true,
		"help":         true,
	}
)

// stripUnquotedComment 剥离单行 Shell 命令末尾未在引号内的 `# ...` 注释。
func stripUnquotedComment(line string) string {
	inSingle, inDouble, escaped := false, false, false
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' && !inSingle {
			escaped = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if ch == '#' && !inSingle && !inDouble && (i == 0 || line[i-1] == ' ' || line[i-1] == '\t') {
			return strings.TrimRight(line[:i], " \t")
		}
	}
	return line
}

// joinShellContinuations 合并代码块中的反斜杠续行，保留起始行号以便精准报错。
type numberedShellLine struct {
	line int
	text string
}

func joinShellContinuations(lines []string, startLine int) []numberedShellLine {
	var out []numberedShellLine
	var buf strings.Builder
	bufLine := 0
	for idx, raw := range lines {
		cleaned := stripUnquotedComment(strings.TrimRight(raw, "\r"))
		trimmed := strings.TrimRight(cleaned, " \t")
		if buf.Len() == 0 {
			bufLine = startLine + idx
		}
		if strings.HasSuffix(trimmed, `\`) {
			buf.WriteString(strings.TrimSuffix(trimmed, `\`))
			buf.WriteByte(' ')
			continue
		}
		buf.WriteString(trimmed)
		full := strings.TrimSpace(buf.String())
		buf.Reset()
		if full != "" {
			out = append(out, numberedShellLine{line: bufLine, text: full})
		}
	}
	if full := strings.TrimSpace(buf.String()); full != "" {
		out = append(out, numberedShellLine{line: bufLine, text: full})
	}
	return out
}

// joinPowerShellContinuations 合并 PowerShell 代码块及 .ps1 脚本中的行尾反引号（`）续行。
func joinPowerShellContinuations(lines []string, startLine int) []numberedShellLine {
	var out []numberedShellLine
	var buf strings.Builder
	bufLine := 0
	for idx, raw := range lines {
		cleaned := stripUnquotedComment(strings.TrimRight(raw, "\r"))
		trimmed := strings.TrimRight(cleaned, " \t")
		if buf.Len() == 0 {
			bufLine = startLine + idx
		}
		if strings.HasSuffix(trimmed, "`") {
			buf.WriteString(strings.TrimSuffix(trimmed, "`"))
			buf.WriteByte(' ')
			continue
		}
		buf.WriteString(trimmed)
		full := strings.TrimSpace(buf.String())
		buf.Reset()
		if full != "" {
			out = append(out, numberedShellLine{line: bufLine, text: full})
		}
	}
	if full := strings.TrimSpace(buf.String()); full != "" {
		out = append(out, numberedShellLine{line: bufLine, text: full})
	}
	return out
}

// truncateAtShellControl 截断到当前单条 CLI 调用结束处（遇到未加引号的管道、重定向、分号或命令连接符即停）。
func truncateAtShellControl(s string) string {
	inSingle, inDouble, escaped := false, false, false
	angleDepth := 0 // 跳过 <占位符>（如 --space-id <空间> --status COMPLETED|FAILED）
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' && !inSingle {
			escaped = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if inSingle || inDouble {
			continue
		}
		if ch == '<' && (i == 0 || s[i-1] == ' ' || s[i-1] == '=') {
			// 若同一词或短片段内有闭合 '>'，视为文档 <占位符> 而非输入重定向
			if closeIdx := strings.IndexByte(s[i:], '>'); closeIdx > 1 && closeIdx < 48 && !strings.ContainsAny(s[i:i+closeIdx], "\n;&") {
				angleDepth++
				continue
			}
		}
		if ch == '>' && angleDepth > 0 {
			angleDepth--
			continue
		}
		if angleDepth > 0 {
			continue
		}
		if ch == ';' || ch == '>' || ch == '<' || ch == ')' {
			return strings.TrimSpace(s[:i])
		}
		if ch == '&' && i+1 < len(s) && s[i+1] == '&' {
			return strings.TrimSpace(s[:i])
		}
		if ch == '|' {
			// `a|b` 紧邻字母数字是子命令或枚举简写；两侧有空白的 ` | ` 或 `||` 才是管道/逻辑或
			if (i+1 < len(s) && s[i+1] == '|') || (i > 0 && s[i-1] == ' ') {
				return strings.TrimSpace(s[:i])
			}
		}
	}
	return strings.TrimSpace(s)
}

// splitUnquotedShellCommands 按未在引号或 <占位符> 内的 `;`、`&&`、`||`、` | `、`$(` 切分单行中的多条子命令，
// 确保同一行串联的第二条及后续 moox-cli 调用也不会漏检。
func splitUnquotedShellCommands(line string) []string {
	var parts []string
	start := 0
	inSingle, inDouble, escaped := false, false, false
	angleDepth := 0
	flush := func(end int) {
		if seg := strings.TrimSpace(line[start:end]); seg != "" {
			parts = append(parts, seg)
		}
	}
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' && !inSingle {
			escaped = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if inSingle || inDouble {
			continue
		}
		if ch == '<' && (i == 0 || line[i-1] == ' ' || line[i-1] == '=') {
			if closeIdx := strings.IndexByte(line[i:], '>'); closeIdx > 1 && closeIdx < 48 && !strings.ContainsAny(line[i:i+closeIdx], "\n;&") {
				angleDepth++
				continue
			}
		}
		if ch == '>' && angleDepth > 0 {
			angleDepth--
			continue
		}
		if angleDepth > 0 {
			continue
		}
		if ch == ';' {
			flush(i)
			start = i + 1
			continue
		}
		if ch == '$' && i+1 < len(line) && line[i+1] == '(' {
			flush(i)
			start = i + 2
			i++
			continue
		}
		if ch == '&' && i+1 < len(line) && line[i+1] == '&' {
			flush(i)
			start = i + 2
			i++
			continue
		}
		if ch == '|' {
			if i+1 < len(line) && line[i+1] == '|' {
				flush(i)
				start = i + 2
				i++
				continue
			}
			if i > 0 && line[i-1] == ' ' && i+1 < len(line) && line[i+1] == ' ' {
				flush(i)
				start = i + 1
				continue
			}
		}
	}
	flush(len(line))
	return parts
}

// shellFields 按 Shell 引号与 <占位符> 规则拆词，避免把引号内的参数文本（如 LogsQL 表达式）误拆成独立 Flag。
func shellFields(s string) []string {
	var tokens []string
	var cur strings.Builder
	inToken := false
	inSingle, inDouble, escaped := false, false, false
	angleDepth := 0
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if escaped {
			cur.WriteByte(ch)
			inToken = true
			escaped = false
			continue
		}
		if ch == '\\' && !inSingle {
			escaped = true
			inToken = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			inToken = true
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			inToken = true
			continue
		}
		if !inSingle && !inDouble {
			if ch == '<' && (!inToken || s[i-1] == '=') {
				if closeIdx := strings.IndexByte(s[i:], '>'); closeIdx > 1 && closeIdx < 48 && !strings.ContainsAny(s[i:i+closeIdx], "\n;&") {
					angleDepth++
					cur.WriteByte(ch)
					inToken = true
					continue
				}
			}
			if ch == '>' && angleDepth > 0 {
				angleDepth--
				cur.WriteByte(ch)
				inToken = true
				continue
			}
			if angleDepth == 0 && (ch == ' ' || ch == '\t') {
				if inToken {
					tokens = append(tokens, cur.String())
					cur.Reset()
					inToken = false
				}
				continue
			}
		}
		cur.WriteByte(ch)
		inToken = true
	}
	if inToken {
		tokens = append(tokens, cur.String())
	}
	return tokens
}

func isDocPlaceholderToken(tok string) bool {
	return tok == "…" || tok == "..." || tok == `"$@"` || tok == "$@" ||
		strings.HasPrefix(tok, "<") || strings.HasPrefix(tok, "[") || strings.HasPrefix(tok, "$")
}

func isFlagPlaceholderToken(tok string) bool {
	return strings.HasPrefix(tok, "--<") || strings.HasPrefix(tok, "-<") || tok == "--..." || tok == "--…"
}

func lookupCobraFlag(cmd *cobra.Command, name string) (found bool, isBool bool) {
	if name == "help" || name == "version" {
		return true, true
	}
	for _, fs := range []*pflag.FlagSet{cmd.Flags(), cmd.PersistentFlags(), cmd.InheritedFlags()} {
		if f := fs.Lookup(name); f != nil {
			return true, f.Value.Type() == "bool"
		}
	}
	return false, false
}

func lookupCobraShorthand(cmd *cobra.Command, short string) (found bool, isBool bool) {
	if short == "h" {
		return true, true
	}
	for _, fs := range []*pflag.FlagSet{cmd.Flags(), cmd.PersistentFlags(), cmd.InheritedFlags()} {
		if f := fs.ShorthandLookup(short); f != nil {
			return true, f.Value.Type() == "bool"
		}
	}
	return false, false
}

func parseFlagToken(cmd *cobra.Command, custom map[string]bool, tok string) (isFlag bool, known bool, isBool bool, display string) {
	// 剥离文档可选参数语法 `[--flag]` / `--flag]` 外层方括号，让可选参数同样参与真值表校验。
	tok = strings.Trim(tok, "[]")
	if tok == "-" || tok == "--" || isFlagPlaceholderToken(tok) || numericArgPattern.MatchString(tok) || !strings.HasPrefix(tok, "-") {
		return false, false, false, ""
	}
	if strings.HasPrefix(tok, "--") {
		rawName := strings.TrimPrefix(tok, "--")
		name, _, _ := strings.Cut(rawName, "=")
		display = "--" + name
		if name == "" {
			return true, false, false, tok
		}
		if custom != nil {
			b, ok := custom[name]
			return true, ok, b, display
		}
		ok, b := lookupCobraFlag(cmd, name)
		return true, ok, b, display
	}
	rawShort := strings.TrimPrefix(tok, "-")
	short, _, _ := strings.Cut(rawShort, "=")
	display = "-" + short
	if custom != nil {
		if short == "h" {
			return true, true, true, display
		}
		return true, false, false, display
	}
	if len(short) != 1 {
		return true, false, false, display
	}
	ok, b := lookupCobraShorthand(cmd, short)
	return true, ok, b, display
}

func validateGatewayCallTarget(rest []string) []string {
	var pos []string
	hasSpace := false
	gatewayCallCmd := findChild(findChild(rootCmd, "gateway"), "call")
	for i := 0; i < len(rest); i++ {
		rawTok := rest[i]
		if rawTok == "--" {
			break
		}
		tok := strings.Trim(rawTok, "[]")
		if isFlag, _, isBool, _ := parseFlagToken(gatewayCallCmd, nil, tok); isFlag {
			name, _, hasEq := strings.Cut(strings.TrimPrefix(tok, "--"), "=")
			if name == "space-id" {
				hasSpace = true
			}
			if !hasEq && !isBool && i+1 < len(rest) {
				nextIsFlag, _, _, _ := parseFlagToken(gatewayCallCmd, nil, rest[i+1])
				if !nextIsFlag {
					i++
				}
			}
			continue
		}
		pos = append(pos, rawTok)
	}
	if len(pos) < 2 || isDocPlaceholderToken(pos[0]) || isDocPlaceholderToken(pos[1]) ||
		strings.ContainsAny(pos[0], "<>$") || strings.ContainsAny(pos[1], "<>$") {
		return nil
	}
	svc, method := pos[0], pos[1]
	catalog, err := embeddedCatalog()
	if err != nil {
		return []string{fmt.Sprintf("gateway call: 加载服务目录失败: %v", err)}
	}
	svcDef, ok := catalog.Service(svc)
	if !ok {
		return []string{fmt.Sprintf("gateway call: 服务不存在 %s", svc)}
	}
	if _, ok := svcDef.Method(method); !ok {
		return []string{fmt.Sprintf("gateway call: 方法不存在 %s %s", svc, method)}
	}
	if !catalog.Allowed(servicecatalog.OperatorMooxCLI, svc, method) {
		return []string{fmt.Sprintf("gateway call: moox-cli 无权调用 %s %s", svc, method)}
	}
	if reason, denied := gatewayCallDenied[svc+"/"+method]; denied {
		return []string{fmt.Sprintf("gateway call: 已被禁用 %s %s（%s）", svc, method, reason)}
	}
	if !hasSpace && !gatewayCallSpaceOptional(svc, method) {
		return []string{fmt.Sprintf("gateway call: %s %s 缺少必填 --space-id", svc, method)}
	}
	return nil
}

// unknownCommandFlags 解析一条 CLI 调用词序列：既校验子命令存在性（含 "$MOOX_CLI" / "${MOOX_CLI}" / run_moox / PowerShell 调用与前置 PersistentFlag），
// 又校验叶子命令之后（`--` 之前）出现的全部 `-*` Flag（含下划线/大写拼写错误、未知短参数、storage repair-view 透传参数与 gateway call 服务/方法/ACL/空间约束）。
func unknownCommandFlags(root *cobra.Command, tokens []string) (unknownCmds []string, unknownFlags []string) {
	var walk func(current *cobra.Command, prefix []string, rest []string)
	walk = func(current *cobra.Command, prefix []string, rest []string) {
		for len(rest) > 0 && current.HasSubCommands() {
			tok := rest[0]
			if isDocPlaceholderToken(tok) {
				return
			}
			if isFlag, known, isBool, display := parseFlagToken(current, nil, tok); isFlag {
				if !known {
					cmdLabel := strings.Join(prefix, " ")
					if cmdLabel == "" {
						cmdLabel = "moox-cli"
					}
					unknownFlags = append(unknownFlags, fmt.Sprintf("%s: %s", cmdLabel, display))
					return
				}
				if !strings.Contains(tok, "=") && !isBool && len(rest) > 1 {
					nextIsFlag, _, _, _ := parseFlagToken(current, nil, rest[1])
					if !nextIsFlag {
						rest = rest[2:]
						continue
					}
				}
				rest = rest[1:]
				continue
			}
			branches := strings.Split(tok, "|")
			for _, branch := range branches {
				if branch == "" || isDocPlaceholderToken(branch) {
					continue
				}
				next := findChild(current, branch)
				nextPrefix := append(append([]string(nil), prefix...), branch)
				if next == nil {
					unknownCmds = append(unknownCmds, strings.Join(nextPrefix, " "))
					continue
				}
				walk(next, nextPrefix, rest[1:])
			}
			return
		}
		if len(rest) == 0 || current == root {
			return
		}
		cmdPath := strings.Join(prefix, " ")
		var customFlags map[string]bool
		if current.DisableFlagParsing {
			if cmdPath == "storage repair-view" {
				customFlags = storageRepairViewFlags
			} else {
				return
			}
		}
		for i := 0; i < len(rest); i++ {
			tok := rest[i]
			if tok == "--" {
				// `--` 之后是透传给远端或子进程的参数（如 host exec -- rm -rf），不属于当前 Cobra 命令的 Flag
				break
			}
			isFlag, known, isBool, display := parseFlagToken(current, customFlags, tok)
			if !isFlag {
				continue
			}
			if !known {
				unknownFlags = append(unknownFlags, fmt.Sprintf("%s: %s", cmdPath, display))
				continue
			}
			if !strings.Contains(tok, "=") && !isBool && i+1 < len(rest) && rest[i+1] != "--" {
				nextIsFlag, _, _, _ := parseFlagToken(current, customFlags, rest[i+1])
				if !nextIsFlag {
					i++
				}
			}
		}
		if cmdPath == "gateway call" {
			unknownFlags = append(unknownFlags, validateGatewayCallTarget(rest)...)
		}
	}
	walk(root, nil, tokens)
	return unknownCmds, unknownFlags
}

// TestDocumentedSkillCommandFlagsExist 扫描 skills/moox 下全部 Markdown（代码块含续行与 "$MOOX_CLI"、行内反引号）
// 以及辅助脚本中的 moox-cli 调用，确保叶子命令的每一个 --flag 均真实存在，堵住只验子命令不验参数的盲区。
func TestDocumentedSkillCommandFlagsExist(t *testing.T) {
	mountCommands(rootCmd)
	repository, err := filepath.Abs("../../../..")
	require.NoError(t, err)
	skillDir := filepath.Join(repository, "skills", "moox")
	checkedCalls := 0

	checkTokens := func(rel string, line int, raw string, tokens []string, allowProseSkip bool) {
		if len(tokens) == 0 || isDocPlaceholderToken(tokens[0]) {
			return
		}
		// 仅调 `--version` / `--help` 的根级调用跳过子命令检查
		if tokens[0] == "--version" || tokens[0] == "--help" || tokens[0] == "-h" {
			checkedCalls++
			return
		}
		if strings.HasPrefix(tokens[0], "-") {
			if allowProseSkip {
				return
			}
			checkedCalls++
			_, badFlags := unknownCommandFlags(rootCmd, tokens)
			for _, bad := range badFlags {
				assert.Failf(t, "Skill 命令参数不存在", "%s:%d: %s（不存在参数 %s）", rel, line, raw, bad)
			}
			return
		}
		firstBranch := strings.Split(tokens[0], "|")[0]
		if slices.Contains(cliProseWords, tokens[0]) {
			return
		}
		if findChild(rootCmd, firstBranch) == nil {
			if allowProseSkip {
				return
			}
			assert.Failf(t, "Skill 命令不存在", "%s:%d: %s（未知顶层子命令 %q）", rel, line, raw, firstBranch)
			return
		}
		checkedCalls++
		badCmds, badFlags := unknownCommandFlags(rootCmd, tokens)
		for _, bad := range badCmds {
			assert.Failf(t, "Skill 子命令不存在", "%s:%d: %s（不存在子命令：%s）", rel, line, raw, bad)
		}
		for _, bad := range badFlags {
			assert.Failf(t, "Skill 命令参数不存在", "%s:%d: %s（不存在参数 %s）", rel, line, raw, bad)
		}
	}

	checkInvocation := func(rel string, line int, raw, tail string, allowProseSkip bool) {
		truncated := truncateAtShellControl(tail)
		if truncated == "" {
			return
		}
		checkTokens(rel, line, raw, shellFields(truncated), allowProseSkip)
	}

	scanShellTextLine := func(rel string, line int, text string, allowProseSkip bool) {
		for _, seg := range splitUnquotedShellCommands(text) {
			if m := skillCLIInvokePattern.FindStringSubmatch(seg); m != nil {
				checkInvocation(rel, line, text, m[1], allowProseSkip)
			}
		}
	}

	require.NoError(t, filepath.WalkDir(skillDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return walkErr
		}
		name := entry.Name()
		if strings.HasPrefix(name, "test-") {
			return nil
		}
		rel, _ := filepath.Rel(repository, path)
		rawBytes, err := os.ReadFile(path)
		require.NoError(t, err)
		lines := strings.Split(string(rawBytes), "\n")

		if strings.HasSuffix(path, ".md") {
			inFence := false
			fenceLang := ""
			var fenceLines []string
			fenceStart := 0
			for idx, line := range lines {
				trimmed := strings.TrimSpace(line)
				if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
					if !inFence {
						inFence = true
						fenceLang = strings.TrimSpace(strings.TrimLeft(trimmed, "`~"))
						fenceLines = nil
						fenceStart = idx + 2
					} else {
						if fenceLang == "" || fenceLang == "bash" || fenceLang == "sh" || fenceLang == "zsh" || fenceLang == "shell" {
							for _, joined := range joinShellContinuations(fenceLines, fenceStart) {
								scanShellTextLine(rel, joined.line, joined.text, false)
							}
						} else if fenceLang == "powershell" || fenceLang == "pwsh" {
							for _, joined := range joinPowerShellContinuations(fenceLines, fenceStart) {
								for _, m := range skillPSInvokePattern.FindAllStringSubmatch(joined.text, -1) {
									checkInvocation(rel, joined.line, joined.text, m[1], false)
								}
							}
						}
						inFence = false
						fenceLang = ""
					}
					continue
				}
				if inFence {
					fenceLines = append(fenceLines, line)
					continue
				}
				// 行内反引号命令（如 `factor task status --task-id <ID>` 或 `./bin/moox-cli eventbus consumer --stream s --name n`）
				for _, code := range inlineCodePattern.FindAllStringSubmatch(line, -1) {
					snippet := strings.TrimSpace(code[1])
					if slices.ContainsFunc(quotedLogLines, func(logLine string) bool { return strings.HasPrefix(snippet, logLine) }) {
						continue
					}
					matchedExplicit := false
					for _, seg := range splitUnquotedShellCommands(snippet) {
						if m := skillCLIInvokePattern.FindStringSubmatch(seg); m != nil {
							checkInvocation(rel, idx+1, snippet, m[1], false)
							matchedExplicit = true
						}
					}
					if matchedExplicit {
						continue
					}
					// 省略了 moox-cli 前缀且含 `--` 参数的行内命令（如 `factor task status --task-id <ID>`）
					if strings.Contains(snippet, " --") && !strings.Contains(snippet, " | ") {
						checkInvocation(rel, idx+1, snippet, snippet, true)
					}
				}
			}
			return nil
		}

		if strings.HasSuffix(path, ".sh") {
			for _, joined := range joinShellContinuations(lines, 1) {
				scanShellTextLine(rel, joined.line, joined.text, true)
			}
			return nil
		}

		if strings.HasSuffix(path, ".ps1") {
			for _, joined := range joinPowerShellContinuations(lines, 1) {
				for _, m := range skillPSInvokePattern.FindAllStringSubmatch(joined.text, -1) {
					checkInvocation(rel, joined.line, joined.text, m[1], true)
				}
			}
			return nil
		}

		if strings.HasSuffix(path, ".py") {
			fullPy := string(rawBytes)
			for _, listMatch := range pythonCLIListPattern.FindAllStringSubmatchIndex(fullPy, -1) {
				lineNo := 1 + strings.Count(fullPy[:listMatch[0]], "\n")
				body := fullPy[listMatch[2]:listMatch[3]]
				var pyTokens []string
				for _, q := range pythonQuotedStringPat.FindAllStringSubmatch(body, -1) {
					val := q[1]
					if val == "" {
						val = q[2]
					}
					pyTokens = append(pyTokens, val)
				}
				checkTokens(rel, lineNo, strings.TrimSpace(body), pyTokens, false)
			}
		}
		return nil
	}))

	assert.Greater(t, checkedCalls, 120, "期望至少扫描校验 120 条 Skill CLI 调用及 Flag")
}

func TestUnknownCommandFlagsDetectsInvalidLeafFlags(t *testing.T) {
	mountCommands(rootCmd)
	badCmds, badFlags := unknownCommandFlags(rootCmd, []string{"eventbus", "consumer", "--stream", "s", "--durable", "c"})
	assert.Empty(t, badCmds)
	assert.Equal(t, []string{"eventbus consumer: --durable"}, badFlags)

	badCmds, badFlags = unknownCommandFlags(rootCmd, []string{"eventbus", "consumer", "--stream", "s", "--name", "c"})
	assert.Empty(t, badCmds)
	assert.Empty(t, badFlags)

	// `--` 之后的远端命令参数不应被误判为 Cobra Flag
	badCmds, badFlags = unknownCommandFlags(rootCmd, []string{"host", "exec", "--host", "control", "--", "systemctl", "--user", "status", "--no-legend"})
	assert.Empty(t, badCmds)
	assert.Empty(t, badFlags)

	// 前置 PersistentFlag（如 lifecycle --module trade pause --yes）应继续下钻校验叶子子命令 Flag
	badCmds, badFlags = unknownCommandFlags(rootCmd, []string{"lifecycle", "--module", "trade", "pause", "--reason", "x", "--for", "2h", "--yes"})
	assert.Empty(t, badCmds)
	assert.Empty(t, badFlags)

	badCmds, badFlags = unknownCommandFlags(rootCmd, []string{"lifecycle", "--module", "trade", "pause", "--bogus"})
	assert.Empty(t, badCmds)
	assert.Equal(t, []string{"lifecycle pause: --bogus"}, badFlags)

	// 含下划线、大写字母或未知短参数（如 --space_id、--Space-Id、-y）必须被拦截，不能静默跳过
	_, badFlags = unknownCommandFlags(rootCmd, []string{"collector", "status", "--space_id", "crypto"})
	assert.Equal(t, []string{"collector status: --space_id"}, badFlags)
	_, badFlags = unknownCommandFlags(rootCmd, []string{"collector", "status", "--Space-Id", "crypto"})
	assert.Equal(t, []string{"collector status: --Space-Id"}, badFlags)
	_, badFlags = unknownCommandFlags(rootCmd, []string{"setup", "firewall", "-y"})
	assert.Equal(t, []string{"setup firewall: -y"}, badFlags)

	// DisableFlagParsing 命令 storage repair-view 应按远端真值表校验 Flag
	_, badFlags = unknownCommandFlags(rootCmd, []string{"storage", "repair-view", "--space-id", "crypto", "--dataset-id", "ds", "--restart=false", "--yes"})
	assert.Empty(t, badFlags)
	_, badFlags = unknownCommandFlags(rootCmd, []string{"storage", "repair-view", "--space-id", "crypto", "--bad-flag"})
	assert.Equal(t, []string{"storage repair-view: --bad-flag"}, badFlags)

	// gateway call 应校验服务目录方法存在性、CLI ACL 与必填 --space-id
	_, badFlags = unknownCommandFlags(rootCmd, []string{"gateway", "call", "trpc.moox.storage.PrimaryStore", "ReadRows", "--space-id", "crypto", "--data", "{}"})
	assert.Empty(t, badFlags)
	_, badFlags = unknownCommandFlags(rootCmd, []string{"gateway", "call", "trpc.moox.storage.PrimaryStore", "ReadRows", "--data", "{}"})
	assert.Equal(t, []string{"gateway call: trpc.moox.storage.PrimaryStore ReadRows 缺少必填 --space-id"}, badFlags)
	_, badFlags = unknownCommandFlags(rootCmd, []string{"gateway", "call", "trpc.moox.storage.PrimaryStore", "NoSuchMethod", "--space-id", "crypto"})
	assert.Equal(t, []string{"gateway call: 方法不存在 trpc.moox.storage.PrimaryStore NoSuchMethod"}, badFlags)

	// 单行串联命令切分与 $(...) 右括号截断校验
	segs := splitUnquotedShellCommands(`run_moox setup validate --file ./moox.toml && "${MOOX_CLI}" doctor alerts --format text`)
	assert.Len(t, segs, 2)
	assert.Equal(t, "factor local functions --json", truncateAtShellControl("factor local functions --json)"))

	// 非布尔参数漏写值时不应吞掉紧随的非法参数；gateway call 前带 [--yes] 时仍须校验方法名
	_, badFlags = unknownCommandFlags(rootCmd, []string{"collector", "kline", "backfill", "--space-id", "crypto", "--avoid", "--bogus-flag"})
	assert.Equal(t, []string{"collector kline backfill: --bogus-flag"}, badFlags)
	_, badFlags = unknownCommandFlags(rootCmd, []string{"gateway", "call", "[--yes]", "trpc.moox.storage.PrimaryStore", "NoSuchMethod", "--space-id", "crypto"})
	assert.Equal(t, []string{"gateway call: 方法不存在 trpc.moox.storage.PrimaryStore NoSuchMethod"}, badFlags)
}
