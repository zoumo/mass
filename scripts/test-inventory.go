//go:build ignore

// test-inventory reads go list -json and inventories the tests in the selected files.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

type goPackage struct {
	ImportPath   string
	Dir          string
	TestGoFiles  []string
	XTestGoFiles []string
}

func main() {
	if err := inventory(os.Stdin, os.Stdout); err != nil {
		log.Fatal(err)
	}
}

func inventory(input io.Reader, output io.Writer) error {
	decoder := json.NewDecoder(input)
	encoder := json.NewEncoder(output)
	for {
		var pkg goPackage
		if err := decoder.Decode(&pkg); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		tests, err := packageTests(pkg)
		if err != nil {
			return err
		}
		if err := encoder.Encode(struct {
			ImportPath string   `json:"importPath"`
			Tests      []string `json:"tests"`
		}{pkg.ImportPath, tests}); err != nil {
			return err
		}
	}
}

func packageTests(pkg goPackage) ([]string, error) {
	tests := []string{}
	seen := make(map[string]bool)
	for _, name := range append(pkg.TestGoFiles, pkg.XTestGoFiles...) {
		file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(pkg.Dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil {
				continue
			}
			name := fn.Name.Name
			suffix, isTest := strings.CutPrefix(name, "Test")
			if isTest && name != "TestMain" && !startsLower(suffix) {
				if seen[name] {
					return nil, fmt.Errorf("%s: duplicate top-level test %s", pkg.ImportPath, name)
				}
				seen[name] = true
				tests = append(tests, name)
			}
		}
	}
	return tests, nil
}

func startsLower(name string) bool {
	first, _ := utf8.DecodeRuneInString(name)
	return unicode.IsLower(first)
}
