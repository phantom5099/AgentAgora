package app_test

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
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
