package nxdeps

import (
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestAffectedProjectsWalksReverseDependencies(t *testing.T) {
	raw := []byte(`{
	  "graph": {
	    "nodes": {
	      "web": {"name":"web","data":{"root":"apps/web"}},
	      "api": {"name":"api","data":{"root":"apps/api"}},
	      "shared": {"name":"shared","data":{"root":"libs/shared"}}
	    },
	    "dependencies": {
	      "web": [{"source":"web","target":"shared","type":"static"}],
	      "api": [{"source":"api","target":"shared","type":"static"}],
	      "shared": []
	    }
	  }
	}`)
	graph, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	affected, unknown := graph.AffectedProjects([]string{"libs/shared/src/index.ts"})
	if len(unknown) != 0 {
		t.Fatalf("unknown=%v", unknown)
	}
	if want := []string{"api", "shared", "web"}; !reflect.DeepEqual(affected, want) {
		t.Fatalf("affected=%v want=%v", affected, want)
	}
}

func TestUnknownNxInputFailsConservativeAtCallerBoundary(t *testing.T) {
	raw := []byte(`{"graph":{"nodes":{"web":{"name":"web","data":{"root":"apps/web"}}},"dependencies":{"web":[]}}}`)
	graph, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	affected, unknown := graph.AffectedProjects([]string{"nx.json"})
	if len(affected) != 0 || len(unknown) != 1 || unknown[0] != "nx.json" {
		t.Fatalf("affected=%v unknown=%v", affected, unknown)
	}
}

func TestExportedProjectGraph(t *testing.T) {
	raw, err := os.ReadFile("testdata/project-graph.json")
	if err != nil {
		t.Fatal(err)
	}
	graph, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	affected, unknown := graph.AffectedProjects([]string{"libs/prices/src/index.ts"})
	want := []string{"@shop/cart", "@shop/prices", "store", "store-e2e"}
	if !graph.HasProject("admin") || len(unknown) != 0 || !reflect.DeepEqual(affected, want) {
		t.Fatalf("affected=%v unknown=%v want=%v", affected, unknown, want)
	}

	// A partial export must never establish that a consumer is unaffected.
	for _, tc := range []struct{ name, before, after string }{
		{"missing dependencies", `"dependencies":`, `"omitted":`},
		{"missing consumer", `"store": [{"source":"store","target":"@shop/cart","type":"dynamic"}],`, ""},
		{"null list", `"admin": []`, `"admin": null`},
		{"wrong source", `"source":"store"`, `"source":"admin"`},
		{"missing source", `"source":"store",`, ""},
		{"wrong node key", `"store": {"name"`, `"other": {"name"`},
		{"missing root", `"root":"apps/store",`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			broken := strings.Replace(string(raw), tc.before, tc.after, 1)
			if _, err := Parse([]byte(broken)); err == nil {
				t.Fatal("accepted incomplete or inconsistent project graph")
			}
		})
	}
}

func TestAffectedProjectsPreservesTrailingSpaceInProjectRoot(t *testing.T) {
	graph, err := Parse([]byte(`{
		"graph": {
			"nodes": {
				"parent": {"data":{"root":"libs"}},
				"child": {"data":{"root":"libs/shared "}},
				"web": {"data":{"root":"apps/web"}}
			},
			"dependencies": {
				"parent": [],
				"child": [],
				"web": [{"source":"web","target":"child","type":"static"}]
			}
		}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	affected, unknown := graph.AffectedProjects([]string{"libs/shared /index.ts"})
	want := []string{"child", "parent", "web"}
	if len(unknown) != 0 || !reflect.DeepEqual(affected, want) {
		t.Fatalf("affected=%v unknown=%v want=%v", affected, unknown, want)
	}
}
