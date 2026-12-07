//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package engine_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestL0ZeroFrameworkDependencies enforces that agent/cliagent/engine/go.mod
// never depends on trpc-agent-go, trpc-go, ORM/SQLite, AG-UI/A2A bridges, or
// internal business modules.
func TestL0ZeroFrameworkDependencies(t *testing.T) {
	data, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	forbidden := []string{
		"trpc.group/trpc-go/trpc-agent-go ",
		"trpc.group/trpc-go/trpc-agent-go\t",
		"trpc.group/trpc-go/trpc-go",
		"git.code.oa.com/",
		"git.woa.com/",
		"trpc-a2a-go",
		"ag-ui-protocol",
		"sqlite",
		"gorm.io/",
	}
	lines := strings.Split(string(data), "\n")
	for idx, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "//") || strings.HasPrefix(line, "module ") {
			continue
		}
		for _, bad := range forbidden {
			if strings.Contains(line, bad) {
				t.Errorf("go.mod:%d contains forbidden dependency %q: %s", idx+1, strings.TrimSpace(bad), line)
			}
		}
	}
}

// TestL0NoSleepInOfflineTests enforces zero time.Sleep in offline unit and
// conformance tests. Live smoke tests tagged with `//go:build live_` or lines
// explicitly annotated with `//lint:allow-sleep` are exempted.
func TestL0NoSleepInOfflineTests(t *testing.T) {
	fset := token.NewFileSet()
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if d.Name() == "testdata" || strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}

		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if hasLiveBuildTag(string(src)) {
			return nil
		}
		lines := strings.Split(string(src), "\n")

		file, err := parser.ParseFile(fset, path, src, parser.ParseComments)
		if err != nil {
			t.Errorf("parse %s: %v", path, err)
			return nil
		}

		timeAliases := map[string]bool{}
		for _, imp := range file.Imports {
			if strings.Trim(imp.Path.Value, `"`) == "time" {
				if imp.Name != nil {
					timeAliases[imp.Name.Name] = true
				} else {
					timeAliases["time"] = true
				}
			}
		}
		if len(timeAliases) == 0 {
			return nil
		}

		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Sleep" {
				return true
			}
			ident, ok := sel.X.(*ast.Ident)
			if !ok || !timeAliases[ident.Name] {
				return true
			}
			pos := fset.Position(call.Pos())
			if pos.Line >= 1 && pos.Line <= len(lines) && strings.Contains(lines[pos.Line-1], "lint:allow-sleep") {
				return true
			}
			t.Errorf("%s:%d: forbidden time.Sleep in offline test; inject FakeClock or explicit channel synchronization instead", path, pos.Line)
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("walk engine tree: %v", err)
	}
}

// TestL0CoreStructsNoBusinessFields prevents business-domain fields from
// leaking into framework-agnostic core structs (use Metadata or Extension).
func TestL0CoreStructsNoBusinessFields(t *testing.T) {
	coreStructs := map[string]bool{
		"AgentSpec":  true,
		"AuthSpec":   true,
		"EnvOverlay": true,
		"Input":      true,
		"Event":      true,
		"Checkpoint": true,
		"Terminal":   true,
		"Failure":    true,
		"Result":     true,
	}
	forbiddenFields := map[string]bool{
		"UserID":     true,
		"TenantID":   true,
		"TaskID":     true,
		"WorkflowID": true,
		"AppName":    true,
		"OrgID":      true,
		"ProjectID":  true,
	}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read engine dir: %v", err)
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, entry.Name(), nil, 0)
		if err != nil {
			t.Errorf("parse %s: %v", entry.Name(), err)
			continue
		}
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, spec := range gd.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok || !coreStructs[ts.Name.Name] {
					continue
				}
				st, ok := ts.Type.(*ast.StructType)
				if !ok || st.Fields == nil {
					continue
				}
				for _, field := range st.Fields.List {
					for _, name := range field.Names {
						if forbiddenFields[name.Name] {
							pos := fset.Position(name.Pos())
							t.Errorf("%s:%d: core struct %s must not declare business field %q (use Metadata or Extension)",
								entry.Name(), pos.Line, ts.Name.Name, name.Name)
						}
					}
				}
			}
		}
	}
}

// TestL0NoUncontrolledOSEnviron enforces that os.Environ() is never called
// outside the whitelisted environment builder in profile/env.go.
func TestL0NoUncontrolledOSEnviron(t *testing.T) {
	fset := token.NewFileSet()
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if d.Name() == "testdata" || strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		norm := filepath.ToSlash(path)
		if norm == "profile/env.go" {
			return nil
		}

		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Errorf("parse %s: %v", path, err)
			return nil
		}
		osAliases := map[string]bool{}
		for _, imp := range file.Imports {
			if strings.Trim(imp.Path.Value, `"`) == "os" {
				if imp.Name != nil {
					osAliases[imp.Name.Name] = true
				} else {
					osAliases["os"] = true
				}
			}
		}
		if len(osAliases) == 0 {
			return nil
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Environ" {
				return true
			}
			ident, ok := sel.X.(*ast.Ident)
			if !ok || !osAliases[ident.Name] {
				return true
			}
			pos := fset.Position(call.Pos())
			t.Errorf("%s:%d: forbidden os.Environ() outside profile/env.go whitelisted env builder", path, pos.Line)
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("walk engine tree: %v", err)
	}
}

// TestL0NoDeprecatedV1Relics guards against reintroducing explicitly discarded
// v1 abstractions (local OAuth AuthLink sharing) into exported root symbols.
func TestL0NoDeprecatedV1Relics(t *testing.T) {
	forbiddenSymbols := []string{"AuthLink", "CloneProfile"}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read engine dir: %v", err)
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, entry.Name(), nil, 0)
		if err != nil {
			t.Errorf("parse %s: %v", entry.Name(), err)
			continue
		}
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range gd.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					checkForbiddenName(t, fset, entry.Name(), s.Name, forbiddenSymbols)
				case *ast.ValueSpec:
					for _, n := range s.Names {
						checkForbiddenName(t, fset, entry.Name(), n, forbiddenSymbols)
					}
				}
			}
		}
	}
}

func checkForbiddenName(t *testing.T, fset *token.FileSet, file string, ident *ast.Ident, forbidden []string) {
	t.Helper()
	for _, bad := range forbidden {
		if strings.Contains(ident.Name, bad) {
			pos := fset.Position(ident.Pos())
			t.Errorf("%s:%d: exported symbol %q reintroduces discarded v1 concept %q", file, pos.Line, ident.Name, bad)
		}
	}
}

func hasLiveBuildTag(src string) bool {
	for _, line := range strings.Split(src, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "package ") {
			return false
		}
		if strings.HasPrefix(trimmed, "//go:build ") && strings.Contains(trimmed, "live_") {
			return true
		}
	}
	return false
}
