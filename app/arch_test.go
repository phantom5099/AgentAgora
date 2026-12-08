package app_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

const modulePrefix = "github.com/phantom5099/AgentAgora"

var allowedAppTopDirs = map[string]bool{
	"cmd":      true,
	"edge":     true,
	"domain":   true,
	"platform": true,
}

var allowedEdgeSurfaces = map[string]bool{
	"cli":     true,
	"httpapi": true,
	"mcp":     true,
}

// Grab-bag package names are banned so every type lives in its owning domain or platform package.
var forbiddenPkgNames = map[string]bool{
	"common":       true,
	"shared":       true,
	"util":         true,
	"utils":        true,
	"helper":       true,
	"helpers":      true,
	"misc":         true,
	"model":        true,
	"models":       true,
	"orchestrator": true,
}

func TestArchitectureLayoutAndImports(t *testing.T) {
	repoRoot := filepath.Clean("..")
	if _, err := os.Stat(filepath.Join(repoRoot, "go.mod")); err != nil {
		t.Fatalf("locate repo root go.mod: %v", err)
	}

	appDir := filepath.Join(repoRoot, "app")
	entries, err := os.ReadDir(appDir)
	if err != nil {
		t.Fatalf("read app dir: %v", err)
	}
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		if !allowedAppTopDirs[entry.Name()] {
			t.Errorf("app/%s: top-level directory not allowed (must be cmd, edge, domain, or platform)", entry.Name())
		}
	}

	fset := token.NewFileSet()
	err = filepath.WalkDir(appDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			relDir, relErr := filepath.Rel(repoRoot, path)
			if relErr != nil {
				return relErr
			}
			relDir = filepath.ToSlash(relDir)
			if reason := checkDirPath(relDir); reason != "" {
				t.Errorf("%s: %s", relDir, reason)
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}

		astFile, parseErr := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if parseErr != nil {
			t.Errorf("parse %s: %v", path, parseErr)
			return nil
		}
		relFile, _ := filepath.Rel(repoRoot, path)
		relFile = filepath.ToSlash(relFile)
		relDir := filepath.ToSlash(filepath.Dir(relFile))

		pkgName := strings.TrimSuffix(astFile.Name.Name, "_test")
		if forbiddenPkgNames[pkgName] {
			t.Errorf("%s: package name %q is forbidden", relFile, astFile.Name.Name)
		}

		isTestFile := strings.HasSuffix(d.Name(), "_test.go")
		for _, imp := range astFile.Imports {
			impPath, unqErr := strconv.Unquote(imp.Path.Value)
			if unqErr != nil {
				t.Errorf("%s: unquote import %s: %v", relFile, imp.Path.Value, unqErr)
				continue
			}
			if reason := checkImport(relDir, isTestFile, impPath); reason != "" {
				pos := fset.Position(imp.Pos())
				t.Errorf("%s:%d: import %q violates architecture: %s", relFile, pos.Line, impPath, reason)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk app/: %v", err)
	}
}

func checkDirPath(relDir string) string {
	parts := strings.Split(relDir, "/")
	base := parts[len(parts)-1]
	if forbiddenPkgNames[base] {
		return "directory name " + strconv.Quote(base) + " is forbidden"
	}
	if len(parts) > 2 && base == "cmd" {
		return "nested cmd directory is forbidden; keep entrypoints in app/cmd"
	}
	if len(parts) >= 2 && parts[0] == "app" && !allowedAppTopDirs[parts[1]] {
		return "top-level app directory " + strconv.Quote(parts[1]) + " not allowed"
	}
	if len(parts) >= 3 && parts[0] == "app" && parts[1] == "edge" && !allowedEdgeSurfaces[parts[2]] {
		return "edge surface " + strconv.Quote(parts[2]) + " must be cli, httpapi, or mcp"
	}
	return ""
}

func checkImport(fromRelDir string, isTestFile bool, imp string) string {
	isInternal := imp == modulePrefix || strings.HasPrefix(imp, modulePrefix+"/")
	var targetRel string
	if strings.HasPrefix(imp, modulePrefix+"/") {
		targetRel = strings.TrimPrefix(imp, modulePrefix+"/")
	}

	// Concrete SQLite adapter may only be wired at composition root app/cmd/* or in *_test.go.
	if isInternal && hasPathPrefix(targetRel, "app/domain/room/sqlite") {
		if !isTestFile && !hasPathPrefix(fromRelDir, "app/cmd") && !hasPathPrefix(fromRelDir, "app/domain/room/sqlite") {
			return "only app/cmd/* (or tests) may import concrete adapter app/domain/room/sqlite"
		}
	}

	// Embedded Web UI assets may only be wired at composition root app/cmd/* (or tests).
	if isInternal && hasPathPrefix(targetRel, "web") {
		if !isTestFile && !hasPathPrefix(fromRelDir, "app/cmd") {
			return "only app/cmd/* (or tests) may import embedded frontend package web"
		}
	}

	switch {
	case hasPathPrefix(fromRelDir, "app/platform"):
		if isInternal && !hasPathPrefix(targetRel, "app/platform") {
			return "app/platform may only import app/platform"
		}

	case strings.HasPrefix(fromRelDir, "app/domain/"):
		dom, _ := splitFirstSeg(strings.TrimPrefix(fromRelDir, "app/domain/"))
		if hasPathPrefix(imp, "github.com/modelcontextprotocol/go-sdk") {
			return "domain packages must stay MCP-SDK agnostic"
		}
		if dom == "room" && !isTestFile && imp == "net/http" {
			return "domain/room must stay HTTP-agnostic"
		}
		if !isInternal || hasPathPrefix(targetRel, "app/platform") {
			return ""
		}
		if strings.HasPrefix(targetRel, "app/domain/") {
			otherDom, _ := splitFirstSeg(strings.TrimPrefix(targetRel, "app/domain/"))
			if otherDom != dom {
				return "domain/" + dom + " must not import sibling domain/" + otherDom
			}
			return ""
		}
		return "domain/" + dom + " must not import upper layers (" + targetRel + ")"

	case strings.HasPrefix(fromRelDir, "app/edge/"):
		if !isInternal {
			return ""
		}
		surface, _ := splitFirstSeg(strings.TrimPrefix(fromRelDir, "app/edge/"))
		if hasPathPrefix(targetRel, "app/cmd") {
			return "app/edge/" + surface + " must not import app/cmd"
		}
		if strings.HasPrefix(targetRel, "app/edge/") {
			otherSurface, _ := splitFirstSeg(strings.TrimPrefix(targetRel, "app/edge/"))
			if otherSurface != surface {
				return "app/edge/" + surface + " must not import sibling edge surface app/edge/" + otherSurface
			}
		}
	}
	return ""
}

func hasPathPrefix(path, prefix string) bool {
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

func splitFirstSeg(rel string) (first, rest string) {
	if idx := strings.IndexByte(rel, '/'); idx >= 0 {
		return rel[:idx], rel[idx+1:]
	}
	return rel, ""
}

func TestCheckImportBoundaryCases(t *testing.T) {
	cases := []struct {
		name     string
		fromDir  string
		isTest   bool
		imp      string
		wantPass bool
	}{
		{"cmd wires sqlite", "app/cmd/agora", false, modulePrefix + "/app/domain/room/sqlite", true},
		{"edge mcp calls domain room", "app/edge/mcp", false, modulePrefix + "/app/domain/room", true},
		{"domain harness uses platform proc", "app/domain/harness", false, modulePrefix + "/app/platform/proc", true},
		{"sibling domains forbidden", "app/domain/room", false, modulePrefix + "/app/domain/harness", false},
		{"sibling edges forbidden", "app/edge/httpapi", false, modulePrefix + "/app/edge/mcp", false},
		{"edge importing sqlite forbidden", "app/edge/httpapi", false, modulePrefix + "/app/domain/room/sqlite", false},
		{"platform importing domain forbidden", "app/platform/paths", false, modulePrefix + "/app/domain/room", false},
		{"domain importing mcp sdk forbidden", "app/domain/harness", false, "github.com/modelcontextprotocol/go-sdk/mcp", false},
		{"cmd wires web embed", "app/cmd/agora", false, modulePrefix + "/web", true},
		{"edge importing web embed forbidden", "app/edge/httpapi", false, modulePrefix + "/web", false},
		{"domain importing web embed forbidden", "app/domain/room", false, modulePrefix + "/web", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reason := checkImport(tc.fromDir, tc.isTest, tc.imp)
			if (reason == "") != tc.wantPass {
				t.Fatalf("checkImport(%q, %v, %q) = %q, wantPass=%v", tc.fromDir, tc.isTest, tc.imp, reason, tc.wantPass)
			}
		})
	}
}

func TestChineseDocCommentCoverage(t *testing.T) {
	repoRoot := filepath.Clean("..")
	if _, err := os.Stat(filepath.Join(repoRoot, "go.mod")); err != nil {
		t.Fatalf("locate repo root go.mod: %v", err)
	}
	var files []string
	err := filepath.WalkDir(filepath.Join(repoRoot, "app"), func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(d.Name(), ".go") && !strings.HasSuffix(d.Name(), "_test.go") {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk app/: %v", err)
	}
	embedPath := filepath.Join(repoRoot, "web", "embed.go")
	if _, statErr := os.Stat(embedPath); statErr != nil {
		t.Fatalf("locate web/embed.go: %v", statErr)
	}
	files = append(files, embedPath)
	if len(files) == 0 {
		t.Fatalf("expected non-empty Go production file set")
	}

	fset := token.NewFileSet()
	var violations []string
	for _, path := range files {
		astFile, parseErr := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if parseErr != nil {
			t.Fatalf("parse %s: %v", path, parseErr)
		}
		rel, _ := filepath.Rel(repoRoot, path)
		rel = filepath.ToSlash(rel)

		if !hasChineseDoc(astFile.Doc) {
			violations = append(violations, rel+":1: 缺少文件/包级中文注释")
		}

		for _, decl := range astFile.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if !hasChineseDoc(d.Doc) {
					pos := fset.Position(d.Pos())
					violations = append(violations, rel+":"+strconv.Itoa(pos.Line)+": 函数 "+d.Name.Name+" 缺少中文注释")
				}
			case *ast.GenDecl:
				if d.Tok == token.TYPE {
					for _, spec := range d.Specs {
						ts, ok := spec.(*ast.TypeSpec)
						if !ok {
							continue
						}
						if !hasChineseDoc(ts.Doc) && (len(d.Specs) != 1 || !hasChineseDoc(d.Doc)) {
							pos := fset.Position(ts.Pos())
							violations = append(violations, rel+":"+strconv.Itoa(pos.Line)+": 类型 "+ts.Name.Name+" 缺少中文注释")
						}
						checkTypeExprDocs(fset, rel, ts.Name.Name, ts.Type, &violations)
					}
				} else if d.Tok == token.CONST || d.Tok == token.VAR {
					blockHasDoc := len(d.Specs) == 1 && hasChineseDoc(d.Doc)
					for _, spec := range d.Specs {
						vs, ok := spec.(*ast.ValueSpec)
						if !ok {
							continue
						}
						if vs.Comment != nil {
							pos := fset.Position(vs.Comment.Pos())
							violations = append(violations, rel+":"+strconv.Itoa(pos.Line)+": 常量/变量 "+valueSpecLabel(vs)+" 禁止使用行尾注释，请移至声明正上方")
						}
						specHasDoc := hasChineseDoc(vs.Doc)
						if !specHasDoc && !blockHasDoc {
							pos := fset.Position(vs.Pos())
							violations = append(violations, rel+":"+strconv.Itoa(pos.Line)+": 常量/变量 "+valueSpecLabel(vs)+" 缺少独立前置中文注释（禁止行尾注释）")
						}
					}
				}
			}
		}
	}

	if len(violations) > 0 {
		t.Fatalf("Go 中文注释覆盖率未达标（共 %d 处）:\n%s", len(violations), strings.Join(violations, "\n"))
	}
}

func checkTypeExprDocs(fset *token.FileSet, rel, typeName string, expr ast.Expr, violations *[]string) {
	switch t := expr.(type) {
	case *ast.StructType:
		if t.Fields == nil {
			return
		}
		for _, field := range t.Fields.List {
			label := fieldLabel(field)
			if field.Comment != nil {
				pos := fset.Position(field.Comment.Pos())
				*violations = append(*violations, rel+":"+strconv.Itoa(pos.Line)+": 结构体 "+typeName+" 字段 "+label+" 禁止使用行尾注释，请移至字段正上方")
			}
			if !hasChineseDoc(field.Doc) {
				pos := fset.Position(field.Pos())
				*violations = append(*violations, rel+":"+strconv.Itoa(pos.Line)+": 结构体 "+typeName+" 字段 "+label+" 缺少独立前置中文注释（禁止行尾注释）")
			}
			checkTypeExprDocs(fset, rel, typeName+"."+label, field.Type, violations)
		}
	case *ast.InterfaceType:
		if t.Methods == nil {
			return
		}
		for _, method := range t.Methods.List {
			if method.Comment != nil {
				pos := fset.Position(method.Comment.Pos())
				*violations = append(*violations, rel+":"+strconv.Itoa(pos.Line)+": 接口 "+typeName+" 成员 "+fieldLabel(method)+" 禁止使用行尾注释，请移至成员正上方")
			}
			if !hasChineseDoc(method.Doc) {
				pos := fset.Position(method.Pos())
				*violations = append(*violations, rel+":"+strconv.Itoa(pos.Line)+": 接口 "+typeName+" 成员 "+fieldLabel(method)+" 缺少独立前置中文注释（禁止行尾注释）")
			}
		}
	case *ast.StarExpr:
		checkTypeExprDocs(fset, rel, typeName, t.X, violations)
	case *ast.ArrayType:
		checkTypeExprDocs(fset, rel, typeName, t.Elt, violations)
	case *ast.MapType:
		checkTypeExprDocs(fset, rel, typeName, t.Value, violations)
	}
}

func valueSpecLabel(vs *ast.ValueSpec) string {
	names := make([]string, 0, len(vs.Names))
	for _, n := range vs.Names {
		names = append(names, n.Name)
	}
	return strings.Join(names, ",")
}

func fieldLabel(f *ast.Field) string {
	if len(f.Names) > 0 {
		names := make([]string, 0, len(f.Names))
		for _, n := range f.Names {
			names = append(names, n.Name)
		}
		return strings.Join(names, ",")
	}
	return "<embedded>"
}

func hasChineseDoc(cg *ast.CommentGroup) bool {
	if cg == nil {
		return false
	}
	for _, r := range cg.Text() {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}
