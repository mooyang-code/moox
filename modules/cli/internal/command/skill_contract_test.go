package command

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	markdownLinkPattern = regexp.MustCompile(`\[[^\]]*\]\(([^)]+)\)`)
	inlineTickPattern   = regexp.MustCompile("`[^`\n]*`")
)

func skillRepoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../../../..")
	require.NoError(t, err)
	return root
}

// TestSkillRoutingTableCoversAllReferences 保证 skills/moox/references/*.md
// 每一份参考文档都在 SKILL.md 的“按场景找文档”路由表中登记，避免新增文档成为孤岛。
func TestSkillRoutingTableCoversAllReferences(t *testing.T) {
	repo := skillRepoRoot(t)
	skillPath := filepath.Join(repo, "skills", "moox", "SKILL.md")
	raw, err := os.ReadFile(skillPath)
	require.NoError(t, err)

	section := extractMarkdownSection(string(raw), "## 按场景找文档")
	require.NotEmpty(t, section, "SKILL.md 缺少“## 按场景找文档”章节")

	refs, err := filepath.Glob(filepath.Join(repo, "skills", "moox", "references", "*.md"))
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(refs), 25, "期望 references 目录下至少有 25 篇参考文档")

	sort.Strings(refs)
	for _, ref := range refs {
		target := "references/" + filepath.Base(ref)
		assert.Containsf(t, section, target, "SKILL.md“按场景找文档”路由表缺少 %s", target)
	}
}

func extractMarkdownSection(doc, heading string) string {
	lines := strings.Split(doc, "\n")
	start := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == heading {
			start = i
			break
		}
	}
	if start < 0 {
		return ""
	}
	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		if strings.HasPrefix(lines[i], "## ") {
			end = i
			break
		}
	}
	return strings.Join(lines[start:end], "\n")
}

// TestSkillLinksAreSelfContained 保证 skills/moox/ 内所有非外网相对 Markdown 链接
// 都指向 skills/moox/ 内部且文件真实存在，打包分发 skill 时不会出现悬空相对路径。
func TestSkillLinksAreSelfContained(t *testing.T) {
	repo := skillRepoRoot(t)
	skillRoot := filepath.Join(repo, "skills", "moox")
	checkedLinks := 0

	err := filepath.WalkDir(skillRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(path, ".md") {
			return nil
		}
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		relFile, _ := filepath.Rel(repo, path)

		inFence := false
		for lineno, line := range strings.Split(string(raw), "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
				inFence = !inFence
				continue
			}
			if inFence {
				continue
			}
			// 剥离行内代码片段中的示例文本，避免误判正则表达式或代码示例。
			stripped := inlineTickPattern.ReplaceAllString(line, "")
			for _, match := range markdownLinkPattern.FindAllStringSubmatch(stripped, -1) {
				target := strings.TrimSpace(match[1])
				if target == "" {
					continue
				}
				// 去除可选 title，如 (foo.md "说明")
				if fields := strings.Fields(target); len(fields) > 0 {
					target = strings.Trim(fields[0], "<>")
				}
				if strings.HasPrefix(target, "http://") ||
					strings.HasPrefix(target, "https://") ||
					strings.HasPrefix(target, "mailto:") ||
					strings.HasPrefix(target, "#") {
					continue
				}
				pathPart, _, _ := strings.Cut(target, "#")
				if pathPart == "" {
					continue
				}
				checkedLinks++
				resolved := filepath.Clean(filepath.Join(filepath.Dir(path), pathPart))
				relToSkill, err := filepath.Rel(skillRoot, resolved)
				require.NoError(t, err)
				if relToSkill == ".." || strings.HasPrefix(relToSkill, ".."+string(filepath.Separator)) {
					assert.Failf(t, "相对链接超出 skills/moox 目录", "%s:%d 链接 %q 越界到 %s", relFile, lineno+1, target, relToSkill)
					continue
				}
				if _, statErr := os.Stat(resolved); statErr != nil {
					assert.Failf(t, "本地链接目标不存在", "%s:%d 链接 %q -> %s (%v)", relFile, lineno+1, target, resolved, statErr)
				}
			}
		}
		return nil
	})
	require.NoError(t, err)
	assert.Greater(t, checkedLinks, 30, "期望至少校验 30 个 skill 本地链接")
}

// TestMonitorAttentionDocsCoverAllAttentionKeys 扫描全仓所有通过 report.AttentionKind 声明的
// moox_attention_active 关注项，保证它们全部登记在 skills/moox/references/monitor-attention.md 中。
func TestMonitorAttentionDocsCoverAllAttentionKeys(t *testing.T) {
	repo := skillRepoRoot(t)
	kinds, err := collectRepoAttentionKinds(filepath.Join(repo, "modules"))
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(kinds), 40, "期望从 modules/ 提取出至少 40 个 attention kind，实际仅提取到 %d 个", len(kinds))

	docPath := filepath.Join(repo, "skills", "moox", "references", "monitor-attention.md")
	raw, err := os.ReadFile(docPath)
	require.NoError(t, err)
	doc := string(raw)

	var keys []string
	for k := range kinds {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, kind := range keys {
		token := "`" + kind + "`"
		assert.Containsf(t, doc, token, "monitor-attention.md 缺少关注项 %s（来源：%s）", kind, kinds[kind])
	}
	t.Logf("verified all %d attention kinds across modules/ are documented in monitor-attention.md", len(keys))
}

func collectRepoAttentionKinds(modulesRoot string) (map[string]string, error) {
	pkgDirs := map[string]struct{}{}
	err := filepath.WalkDir(modulesRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if name := d.Name(); name == "testdata" || name == "node_modules" || strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			pkgDirs[filepath.Dir(path)] = struct{}{}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	result := map[string]string{}
	fset := token.NewFileSet()
	for dir := range pkgDirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		var files []*ast.File
		var filePaths []string
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
				continue
			}
			full := filepath.Join(dir, entry.Name())
			parsed, err := parser.ParseFile(fset, full, nil, 0)
			if err != nil {
				return nil, fmt.Errorf("parse %s: %w", full, err)
			}
			files = append(files, parsed)
			filePaths = append(filePaths, full)
		}

		// 收集当前包内所有字符串常量，供解析 {Kind: AttentionXxx} 使用。
		consts := map[string]string{}
		for _, f := range files {
			for _, decl := range f.Decls {
				gen, ok := decl.(*ast.GenDecl)
				if !ok || gen.Tok != token.CONST {
					continue
				}
				for _, spec := range gen.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for i, name := range vs.Names {
						if i >= len(vs.Values) {
							continue
						}
						if s, ok := extractStringLit(vs.Values[i]); ok {
							consts[name.Name] = s
						}
					}
				}
			}
		}

		for idx, f := range files {
			filePath := filePaths[idx]
			var parseErr error
			ast.Inspect(f, func(n ast.Node) bool {
				if parseErr != nil {
					return false
				}
				cl, ok := n.(*ast.CompositeLit)
				if !ok {
					return true
				}
				if isAttentionKindSliceType(cl.Type) {
					for _, elt := range cl.Elts {
						elemLit, ok := elt.(*ast.CompositeLit)
						if !ok {
							continue
						}
						kind, err := resolveAttentionKindValue(elemLit, consts)
						if err != nil {
							parseErr = fmt.Errorf("%s: %w", filePath, err)
							return false
						}
						result[kind] = filePath
					}
					return false
				}
				if isAttentionKindStructType(cl.Type) {
					kind, err := resolveAttentionKindValue(cl, consts)
					if err != nil {
						parseErr = fmt.Errorf("%s: %w", filePath, err)
						return false
					}
					result[kind] = filePath
					return false
				}
				return true
			})
			if parseErr != nil {
				return nil, parseErr
			}
		}
	}
	return result, nil
}

func isAttentionKindSliceType(expr ast.Expr) bool {
	at, ok := expr.(*ast.ArrayType)
	if !ok {
		return false
	}
	return isAttentionKindStructType(at.Elt)
}

func isAttentionKindStructType(expr ast.Expr) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "AttentionKind" {
		return false
	}
	ident, ok := sel.X.(*ast.Ident)
	return ok && ident.Name == "report"
}

func resolveAttentionKindValue(cl *ast.CompositeLit, consts map[string]string) (string, error) {
	var kindExpr ast.Expr
	for i, elt := range cl.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "Kind" {
				kindExpr = kv.Value
				break
			}
		} else if i == 0 {
			kindExpr = elt
		}
	}
	if kindExpr == nil {
		return "", fmt.Errorf("report.AttentionKind literal missing Kind field")
	}
	if s, ok := extractStringLit(kindExpr); ok {
		return s, nil
	}
	if id, ok := kindExpr.(*ast.Ident); ok {
		if s, found := consts[id.Name]; found {
			return s, nil
		}
		return "", fmt.Errorf("unresolved AttentionKind const %q", id.Name)
	}
	return "", fmt.Errorf("unsupported AttentionKind expression %T", kindExpr)
}

func extractStringLit(expr ast.Expr) (string, bool) {
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	val, err := strconv.Unquote(lit.Value)
	if err != nil {
		return "", false
	}
	return val, true
}
