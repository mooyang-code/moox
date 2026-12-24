// errorlang 检查接口层（各模块的 rpc 目录）与命令行返回给人看的报错是不是中文：
// 管理台把后端的报错原样显示，英文报错会直接出现在页面上。用法：go run ./tools/errorlang <目录>...
//
// 只看错误构造函数（errors.New、fmt.Errorf 等）里的字符串字面量；只有标识符、错误码或占位符的不算。
package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

func main() {
	var found []string
	for _, root := range os.Args[1:] {
		problems, err := scan(root)
		if err != nil {
			fmt.Fprintln(os.Stderr, "检查报错语言失败：", err)
			os.Exit(1)
		}
		found = append(found, problems...)
	}
	if len(found) != 0 {
		fmt.Fprintln(os.Stderr, "下面这些报错会显示给用户，要写成中文：")
		for _, problem := range found {
			fmt.Fprintln(os.Stderr, "  "+problem)
		}
		os.Exit(1)
	}
	fmt.Println("==> 接口与命令行报错语言检查通过")
}

func scan(root string) ([]string, error) {
	var found []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		problems, err := check(path, source)
		found = append(found, problems...)
		return err
	})
	return found, err
}

func check(path string, source []byte) ([]string, error) {
	files := token.NewFileSet()
	file, err := parser.ParseFile(files, path, source, 0)
	if err != nil {
		return nil, err
	}
	var found []string
	ast.Inspect(file, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok || !buildsError(call.Fun) {
			return true
		}
		for _, arg := range call.Args {
			literal, ok := arg.(*ast.BasicLit)
			if !ok || literal.Kind != token.STRING {
				continue
			}
			if text, err := strconv.Unquote(literal.Value); err == nil && english(text) {
				found = append(found, fmt.Sprintf("%s:%d %q", path, files.Position(literal.Pos()).Line, text))
			}
		}
		return true
	})
	return found, nil
}

// buildsError 判断是不是错误构造函数：errors.New、fmt.Errorf，以及各模块自己的 retErr、wrapRPCError、invalidParam 一类。
func buildsError(fun ast.Expr) bool {
	name := ""
	switch fn := fun.(type) {
	case *ast.SelectorExpr:
		if name = fn.Sel.Name; name == "New" {
			pkg, ok := fn.X.(*ast.Ident)
			return ok && pkg.Name == "errors"
		}
	case *ast.Ident:
		name = fn.Name
	}
	return name == "Errorf" || name == "wrapRPCError" || strings.HasPrefix(name, "retErr") || strings.HasPrefix(name, "invalid")
}

var (
	placeholder = regexp.MustCompile(`%(\[\d+\])?[-+# 0-9.]*[a-zA-Z]`)
	twoWords    = regexp.MustCompile(`[A-Za-z]+[ ,]+[A-Za-z]+`)
)

// english 报告一段文字是不是整句英文：没有汉字，去掉占位符后还有两个以上连着的英文单词。
func english(text string) bool {
	if strings.ContainsFunc(text, func(r rune) bool { return unicode.Is(unicode.Han, r) }) {
		return false
	}
	return twoWords.MatchString(placeholder.ReplaceAllString(text, ""))
}
