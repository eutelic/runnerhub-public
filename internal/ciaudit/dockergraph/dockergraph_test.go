package dockergraph

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRunnerHubUIOnlyInvalidatesControlImage(t *testing.T) {
	path := filepath.Join("..", "..", "..", "deploy", "docker", "Dockerfile")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	graph, err := Parse(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	got, err := graph.AffectedTargets([]string{"web/app.js"}, "control", "agent", "deployer", "scaleset")
	if err != nil {
		t.Fatal(err)
	}
	if !got["control"] {
		t.Fatal("web assets must invalidate control image")
	}
	for _, target := range []string{"agent", "deployer", "scaleset"} {
		if got[target] {
			t.Fatalf("web-only change unexpectedly invalidates %s: %+v", target, got)
		}
	}
}

func TestSharedModuleMetadataInvalidatesRootGoImages(t *testing.T) {
	path := filepath.Join("..", "..", "..", "deploy", "docker", "Dockerfile")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	graph, err := Parse(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	got, err := graph.AffectedTargets([]string{"go.mod"}, "control", "agent", "deployer")
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"control", "agent", "deployer"} {
		if !got[target] {
			t.Fatalf("go.mod must invalidate %s: %+v", target, got)
		}
	}
}

func TestRestrictedGraphRejectsUnmodeledInputs(t *testing.T) {
	for _, instruction := range []string{
		"ADD source /src", "COPY docs/*.md /docs/", "COPY --from=0 /out /out",
		"COPY --from=build /out", "COPY source --from=build /out",
		"RUN --mount=type=bind,source=. ls", "ONBUILD COPY source /src",
		"FROM scratch AS Invalid", "COPY dir/../secret /src", "COPY /absolute /src",
		"COPY a\u00a0b /src", "COPY a\vb /src", "COPY a\u2003b c /src", "\u00a0COPY a /src",
	} {
		t.Run(instruction, func(t *testing.T) {
			if _, err := ParseRestricted("FROM scratch AS build\n" + instruction); err == nil {
				t.Fatal("unsupported Dockerfile syntax was accepted")
			}
		})
	}
}

func TestCopyDestinationCannotRedirectStageDependency(t *testing.T) {
	const dockerfile = `FROM scratch AS unrelated
COPY other /other
FROM scratch AS build
COPY source --from=unrelated
FROM scratch AS package
COPY --from=build ./--from=unrelated --from=unrelated
FROM package AS final`
	graph, err := ParseRestricted(dockerfile)
	if err != nil {
		t.Fatal(err)
	}
	for _, changed := range []string{"source", "other"} {
		got, err := graph.AffectedTargets([]string{changed}, "build", "final")
		if err != nil {
			t.Fatal(err)
		}
		want := changed == "source"
		if got["build"] != want || got["final"] != want {
			t.Errorf("change to %q: got %v", changed, got)
		}
	}
}

func TestCopyContextRootWithTrailingSlash(t *testing.T) {
	graph, err := Parse("FROM scratch AS build\nCOPY ./ /app/\nFROM build AS final")
	if err != nil {
		t.Fatal(err)
	}
	got, err := graph.AffectedTargets([]string{"src/main.go"}, "build", "final")
	if err != nil {
		t.Fatal(err)
	}
	if !got["build"] || !got["final"] {
		t.Fatalf("COPY ./ must invalidate build and final: %v", got)
	}
}

func TestAbsoluteSourceInsideAnEarlierStage(t *testing.T) {
	graph, err := ParseRestricted("FROM scratch AS build\nCOPY src/ /src/\nFROM scratch AS final\nCOPY --from=build /out/app /app")
	if err != nil {
		t.Fatal(err)
	}
	for changed, want := range map[string]bool{"src/main.go": true, "out/app": false} {
		if got, err := graph.AffectedTargets([]string{changed}, "final"); err != nil || got["final"] != want {
			t.Errorf("change to %s: got %v, %v", changed, got, err)
		}
	}
}
