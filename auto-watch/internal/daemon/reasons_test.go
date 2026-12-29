package daemon

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// FailureReasons is what the CLI validates --reason against and documents, so a
// reason constant missing from it is a reason nobody can filter on or look up.
func TestFailureReasonsListsEveryReasonConstant(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "daemon.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var declared []string
	ast.Inspect(file, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok || len(spec.Names) != 1 || len(spec.Values) != 1 || !strings.HasPrefix(spec.Names[0].Name, "reason") {
			return true
		}
		if lit, ok := spec.Values[0].(*ast.BasicLit); ok {
			value, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatal(err)
			}
			declared = append(declared, value)
		}
		return true
	})
	listed := slices.Sorted(slices.Values(FailureReasons))
	slices.Sort(declared)
	if len(declared) == 0 || !slices.Equal(declared, listed) {
		t.Fatalf("reason constants = %v, FailureReasons = %v", declared, listed)
	}
}
