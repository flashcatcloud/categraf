package logx

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Code merged from upstream may bring back the standard log package or the
// old "E! " prefixes; this test names the files to migrate.
func TestNoStandardLogInOwnCode(t *testing.T) {
	root := filepath.Join("..", "..")
	dirs := []string{"agent", "api", "config", "heartbeat", "ibex", "inputs", "logs", "parser", "pkg", "prometheus", "writer", "."}
	prefix := regexp.MustCompile(`"[EWIDF]! `)
	for _, dir := range dirs {
		base := filepath.Join(root, dir)
		err := filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if dir == "." && path != base {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			f, err := parser.ParseFile(token.NewFileSet(), path, src, parser.ImportsOnly)
			if err != nil {
				return err
			}
			for _, imp := range f.Imports {
				if p, _ := strconv.Unquote(imp.Path.Value); p == "log" {
					t.Errorf("%s imports the standard log package, use flashcat.cloud/categraf/pkg/logx", path)
				}
			}
			if prefix.Match(src) {
				t.Errorf("%s has a level prefix such as \"E! \", use the logx level functions", path)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
