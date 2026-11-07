package mcpserver

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 注释块长度上限。一个注释块超过这个长度，说明它已经写成散文：结论留代码里，
// 依据与实测数据进文档。
const maxCommentBlockLines = 8

// TestCommentBlocksStayShort 校验本包每个注释块不超过 maxCommentBlockLines 行。
// 注释块 = go/ast 的 CommentGroup：相邻、中间无空行也无代码 token 的注释。
func TestCommentBlocksStayShort(t *testing.T) {
	root := "."
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("读目录失败: %v", err)
	}
	checked := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") {
			continue
		}
		fset := token.NewFileSet()
		src, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatalf("读 %s 失败: %v", name, err)
		}
		file, err := parser.ParseFile(fset, name, src, parser.ParseComments)
		if err != nil {
			t.Fatalf("解析 %s 失败: %v", name, err)
		}
		checked++
		for _, group := range file.Comments {
			first := fset.Position(group.Pos()).Line
			last := fset.Position(group.End()).Line
			if span := last - first + 1; span > maxCommentBlockLines {
				t.Errorf("%s:%d 注释块跨 %d 行（上限 %d）：拆成结论与文档", name, first, span, maxCommentBlockLines)
			}
		}
	}
	if checked == 0 {
		t.Fatal("没有检查到任何 Go 文件")
	}
}

// TestNoRationaleProseInComments 校验注释里不留内部决策痕迹与自夸表述。
// 新增词表条目时同步补本测试。
func TestNoRationaleProseInComments(t *testing.T) {
	banned := []struct{ word, why string }{
		{"用户拍板", "决策归文档"},
		{"用户口径", "决策归文档"},
		{"用户决策", "决策归文档"},
		{"定稿", "决策归文档"},
		{"实测定档", "决策归文档"},
		{"里程碑", "不表功"},
		{"自研起点", "不表功"},
		{"白躺着", "口语"},
		{"瞎等", "口语"},
		{"噪音旋钮", "口语"},
		{"踩坑旋钮", "口语"},
		{"SHARED_KEY", "内部层次不外泄"},
		{"shared 层", "内部层次不外泄"},
		{"反爬", "内部黑话，写“抓取失败”"},
		{"盾页", "内部黑话，写“拦截页”"},
		{"robust", "英文推销词，写具体约束"},
		{"elegant", "英文推销词，写具体约束"},
		{"battle-tested", "英文推销词，写具体约束"},
		{"production-ready", "英文推销词，写具体约束"},
		{"seamlessly", "英文程度副词，不替代事实"},
		{"gracefully", "英文程度副词，不替代事实"},
		{"state-of-the-art", "英文推销词，写具体约束"},
	}

	fset := token.NewFileSet()
	root := "."
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("读目录失败: %v", err)
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") {
			continue
		}
		src, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatalf("读 %s 失败: %v", name, err)
		}
		file, err := parser.ParseFile(fset, name, src, parser.ParseComments)
		if err != nil {
			t.Fatalf("解析 %s 失败: %v", name, err)
		}
		for _, group := range file.Comments {
			for _, c := range group.List {
				if strings.HasPrefix(c.Text, "//go:") {
					continue
				}
				for _, b := range banned {
					if strings.Contains(c.Text, b.word) {
						pos := fset.Position(c.Slash)
						t.Errorf("%s:%d 含「%s」：%s", name, pos.Line, b.word, b.why)
					}
				}
			}
		}
	}
}
