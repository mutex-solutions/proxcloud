package project

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// answerProject is the one customer API path that derives `owner` from the project's memberships and leaves the
// stored creator out when they are no longer a member (#669). A handler that answers the project document directly
// with httpx.OK would skip that rule, so keep the project handlers on answerProject.
func TestProjectAnswersGoThroughAnswerProject(t *testing.T) {
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil || fn.Name.Name == "answerProject" {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || !isHTTPXOK(call) || len(call.Args) < 2 {
					return true
				}
				arg := call.Args[1]
				if filepath.Base(path) == "handler.go" && !isBillingSummary(arg) {
					t.Errorf("%s: %s answers directly with httpx.OK; use answerProject for a project answer",
						fset.Position(call.Pos()), fn.Name.Name)
					return true
				}
				if isProjectLikeAnswer(arg) {
					t.Errorf("%s: %s answers a project-like value directly with httpx.OK; use answerProject",
						fset.Position(call.Pos()), fn.Name.Name)
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func isHTTPXOK(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "OK" {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "httpx"
}

func isBillingSummary(arg ast.Expr) bool {
	call, ok := arg.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	if sel.Sel.Name == "ToSummary" || sel.Sel.Name == "ToPayerSummary" {
		pkg, ok := sel.X.(*ast.Ident)
		return ok && pkg.Name == "billing"
	}
	// A method on the summary, such as WithFinancials.
	if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "billing" {
		return false
	}
	return isBillingSummary(sel.X)
}

func isProjectLikeAnswer(arg ast.Expr) bool {
	if star, ok := arg.(*ast.StarExpr); ok {
		arg = star.X
	}
	id, ok := arg.(*ast.Ident)
	if !ok {
		return false
	}
	return id.Name == "p" || id.Name == "proj" || id.Name == "project"
}
