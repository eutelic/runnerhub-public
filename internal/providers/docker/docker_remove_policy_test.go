package docker

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"testing"
)

// Every Docker container removal in the provider and cgroup capability probe must include -v.
// DinD images declare /var/lib/docker as an anonymous volume; omitting -v
// during startup rollback leaves build data behind even when the worker
// never successfully starts. They also need -f, except in
// removeUnstartedContainer, which must not remove a container that runs.
func TestDockerRemoveCallsAlwaysReclaimAnonymousVolumes(t *testing.T) {
	fset := token.NewFileSet()
	for _, source := range []string{"docker.go", "cgroup.go", "cgroup_budget.go"} {
		removed := 0
		file, err := parser.ParseFile(fset, source, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		function := ""
		ast.Inspect(file, func(n ast.Node) bool {
			if decl, ok := n.(*ast.FuncDecl); ok {
				function = decl.Name.Name
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			selector, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || selector.Sel.Name != "Run" {
				return true
			}

			rmIndex := -1
			for i, arg := range call.Args {
				lit, ok := arg.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				value, err := strconv.Unquote(lit.Value)
				if err == nil && value == "rm" {
					rmIndex = i
					break
				}
			}
			if rmIndex < 0 {
				return true
			}
			removed++
			hasForce, hasVolumes := false, false
			for _, arg := range call.Args[rmIndex+1:] {
				lit, ok := arg.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				value, err := strconv.Unquote(lit.Value)
				if err != nil {
					continue
				}
				if value == "-f" {
					hasForce = true
				}
				if value == "-v" {
					hasVolumes = true
				}
			}
			if wantForce := function != "removeUnstartedContainer"; hasForce != wantForce || !hasVolumes {
				t.Errorf("%s: Docker rm must use -v (%t) and -f (%t, want %t)", fset.Position(call.Pos()), hasVolumes, hasForce, wantForce)
			}
			return true
		})
		if removed == 0 && source != "cgroup.go" { // Probes use removeWorkerContainer in docker.go.
			t.Errorf("%s: no Docker removal calls checked", source)
		}
	}
}
