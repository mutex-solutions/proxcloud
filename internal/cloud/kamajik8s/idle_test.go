package kamajik8s

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// A client that is made for one job and dropped leaves its connection behind: Go keeps it for ever, and so do k3s and a
// Kubernetes API server. A maintenance job that made one every 15 seconds had more than a thousand open after four hours. So every
// transport of the portal says when an idle connection ends, or keeps none.
func TestNoTransportKeepsIdleConnectionsForEver(t *testing.T) {
	seen := 0
	for _, dir := range []string{"../../cloud", "../../platform", "../../platformlife", "../../templateupdates"} {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			ast.Inspect(f, func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				if !ok {
					return true
				}
				sel, ok := lit.Type.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "Transport" {
					return true
				}
				if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "http" {
					return true
				}
				seen++
				for _, e := range lit.Elts {
					if kv, ok := e.(*ast.KeyValueExpr); ok {
						if k, ok := kv.Key.(*ast.Ident); ok && (k.Name == "IdleConnTimeout" || k.Name == "DisableKeepAlives") {
							return true
						}
					}
				}
				t.Errorf("%s: set IdleConnTimeout (or DisableKeepAlives) on this http.Transport", fset.Position(lit.Pos()))
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if seen < 5 {
		t.Fatalf("%d transports found: the search looks in the wrong place", seen)
	}
}
