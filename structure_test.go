package backend_test

import (
	"bufio"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// These tests keep the module's shape from eroding. They need no tools: they
// read the source the way the compiler does.

const modulePath = "github.com/farther-shore/backend-go"

type sourceFile struct {
	path    string // relative to the module root, with forward slashes
	dir     string
	test    bool
	imports []string
	lines   int
}

func moduleSources(t *testing.T) []sourceFile {
	t.Helper()
	var files []sourceFile
	err := filepath.WalkDir(".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if name := entry.Name(); name == "testdata" || (strings.HasPrefix(name, ".") && name != ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		file := sourceFile{
			path: filepath.ToSlash(path), dir: filepath.ToSlash(filepath.Dir(path)),
			test: strings.HasSuffix(path, "_test.go"),
		}
		for _, spec := range parsed.Imports {
			file.imports = append(file.imports, strings.Trim(spec.Path.Value, `"`))
		}
		source, err := os.Open(path)
		if err != nil {
			return err
		}
		defer source.Close()
		scanner := bufio.NewScanner(source)
		scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
		for scanner.Scan() {
			file.lines++
		}
		files = append(files, file)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 20 {
		t.Fatalf("found only %d Go files; the walk is broken", len(files))
	}
	return files
}

func isStandardLibrary(importPath string) bool {
	first, _, _ := strings.Cut(importPath, "/")
	return !strings.Contains(first, ".")
}

func inAdapter(file sourceFile) bool {
	return strings.HasPrefix(file.dir, "gin") || strings.HasPrefix(file.dir, "fiber")
}

func TestCoreDependsOnlyOnTheStandardLibrary(t *testing.T) {
	for _, file := range moduleSources(t) {
		if inAdapter(file) {
			continue
		}
		for _, imported := range file.imports {
			if !isStandardLibrary(imported) && !strings.HasPrefix(imported, modulePath) {
				t.Errorf("%s imports %s: the core module must work with the standard library alone", file.path, imported)
			}
		}
	}
}

func TestPackagesDependInOneDirection(t *testing.T) {
	// What each package may import from this module. Anything not listed is
	// refused, so a new dependency between packages is a deliberate edit here.
	allowed := map[string][]string{
		".":                    {modulePath + "/internal/wire"},
		"internal/wire":        {},
		"backendtest":          {modulePath, modulePath + "/internal/wire"},
		"internal/conformance": {modulePath, modulePath + "/backendtest"},
		"gin":                  {modulePath},
		"fiber":                {modulePath},
	}
	testOnly := map[string][]string{
		".": {modulePath, modulePath + "/backendtest", modulePath + "/internal/conformance", modulePath + "/internal/wire"},
		"gin": {
			modulePath + "/backendtest", modulePath + "/internal/conformance", modulePath + "/internal/wire", modulePath + "/gin",
		},
		"fiber": {
			modulePath + "/backendtest", modulePath + "/internal/conformance", modulePath + "/internal/wire", modulePath + "/fiber",
		},
	}
	for _, file := range moduleSources(t) {
		permitted, known := allowed[file.dir]
		if !known {
			t.Errorf("%s is in a package this test does not know; add %q to the dependency table", file.path, file.dir)
			continue
		}
		if file.test {
			permitted = append(append([]string{}, permitted...), testOnly[file.dir]...)
		}
		for _, imported := range file.imports {
			if !strings.HasPrefix(imported, modulePath) {
				continue
			}
			ok := false
			for _, candidate := range permitted {
				ok = ok || imported == candidate
			}
			if !ok {
				t.Errorf("%s imports %s, which package %q may not depend on", file.path, imported, file.dir)
			}
		}
	}
}

func TestAdaptersUseOnlyThePublicAPI(t *testing.T) {
	for _, file := range moduleSources(t) {
		if !inAdapter(file) || file.test {
			continue
		}
		for _, imported := range file.imports {
			if strings.HasPrefix(imported, modulePath+"/internal") {
				t.Errorf("%s imports %s: an adapter is built on the public API, like any other integration", file.path, imported)
			}
		}
	}
}

func TestNoSourceFileGrowsUnreadable(t *testing.T) {
	const limit = 700
	for _, file := range moduleSources(t) {
		if !file.test && file.lines > limit {
			t.Errorf("%s has %d lines; split it before it passes %d", file.path, file.lines, limit)
		}
	}
}

func TestEveryPackageIsDocumented(t *testing.T) {
	documented := map[string]bool{}
	packages := map[string]bool{}
	for _, file := range moduleSources(t) {
		if file.test {
			continue
		}
		packages[file.dir] = true
		parsed, err := parser.ParseFile(token.NewFileSet(), filepath.FromSlash(file.path), nil, parser.PackageClauseOnly|parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		if parsed.Doc != nil && strings.HasPrefix(parsed.Doc.Text(), "Package "+parsed.Name.Name+" ") {
			documented[file.dir] = true
		}
	}
	for dir := range packages {
		if !documented[dir] {
			t.Errorf("package in %q has no \"Package <name> ...\" comment", dir)
		}
	}
}

func TestExportedNamesAreDocumented(t *testing.T) {
	for _, file := range moduleSources(t) {
		if file.test || strings.HasPrefix(file.dir, "internal") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), filepath.FromSlash(file.path), nil, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		for _, declaration := range parsed.Decls {
			switch d := declaration.(type) {
			case *ast.FuncDecl:
				if !d.Name.IsExported() || d.Doc != nil {
					continue
				}
				// Methods of unexported types are not part of the documented API.
				if d.Recv != nil && !receiverIsExported(d.Recv) {
					continue
				}
				t.Errorf("%s: exported %s has no doc comment", file.path, d.Name.Name)
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					if typed, ok := spec.(*ast.TypeSpec); ok && typed.Name.IsExported() && d.Doc == nil && typed.Doc == nil {
						t.Errorf("%s: exported type %s has no doc comment", file.path, typed.Name.Name)
					}
				}
			}
		}
	}
}

func receiverIsExported(receivers *ast.FieldList) bool {
	if len(receivers.List) == 0 {
		return false
	}
	expression := receivers.List[0].Type
	if star, ok := expression.(*ast.StarExpr); ok {
		expression = star.X
	}
	if index, ok := expression.(*ast.IndexExpr); ok {
		expression = index.X
	}
	name, ok := expression.(*ast.Ident)
	return ok && name.IsExported()
}

// Options are set in code. The one value read from the environment is the
// secret key, in client.go, through the SecretKeyEnv constant.
func TestOnlyTheSecretKeyIsReadFromTheEnvironment(t *testing.T) {
	for _, file := range moduleSources(t) {
		if file.test {
			continue
		}
		source, err := os.ReadFile(filepath.FromSlash(file.path))
		if err != nil {
			t.Fatal(err)
		}
		for _, call := range []string{"os.Getenv(", "os.LookupEnv(", "os.Environ("} {
			for _, line := range strings.Split(string(source), "\n") {
				if !strings.Contains(line, call) {
					continue
				}
				if file.path != "client.go" || !strings.Contains(line, call+"SecretKeyEnv)") {
					t.Errorf("%s reads the environment: %s", file.path, strings.TrimSpace(line))
				}
			}
		}
	}
}
