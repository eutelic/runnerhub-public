package workflowparser

import "testing"

// classifyRun classifies a workflow whose single step runs the script as-is
// (block scalar, so quotes reach the classifier untouched).
func classifyRun(t *testing.T, script string) WorkflowClassification {
	t.Helper()
	source := "on: push\njobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - run: |\n          " + script + "\n"
	got, err := ClassifyWorkflow([]byte(source))
	if err != nil {
		t.Fatalf("%q: %v", script, err)
	}
	return got
}

func TestToolFlagAllowlist(t *testing.T) {
	eligible := []string{
		"go test ./...", "go test -race -count=1 ./...", "go test -run TestFoo ./internal/x", "go test -v -short ./...",
		"go test -timeout 5m ./...", "go test -p 4 ./...", "go test -tags localtest ./tests/soak -count=1",
		"go test -cover -coverprofile=cov/out.txt ./...", "go test -coverprofile cover.out -covermode=atomic ./...",
		"go test -c -o ./bin/x.test ./x", "go test --count=1 ./...", `go test -run "TestA" ./...`,
		"go build ./...", "go build -o bin/app ./cmd/app", "go build -trimpath -o=bin/app .", "go build -tags netgo .",
		"go vet ./...", "go vet -tags integration ./internal/...",
		"pytest", "pytest -q", "pytest -qx -v -s tests/", "pytest -ra", "pytest -rA", "pytest -rp", "pytest -k test_c",
		`pytest -k "test_a and not test_b"`, "pytest -m ci", "pytest --collect-only --color=yes tests/test-c.py",
		"pytest -n 4 tests", "pytest -n auto", "pytest tests/test_a.py::test_x", "pytest --tb=short --maxfail=2",
		"python -m pytest -q tests", "pytest --cov=src -q", "pytest --cov", "pytest --cov=src --cov-report=term-missing",
	}
	for _, script := range eligible {
		if got := classifyRun(t, script); !got.EligibleForSavings() {
			t.Errorf("%q should stay eligible: %+v", script, got)
		}
	}
	rejected := []string{
		// review483b: inner quotes, unbalanced quotes, -C/output dirs, pytest dirs.
		`go build -ldflags="-X main.v=1 '-o' /tmp/testout" .`,
		`go build -ldflags='-X main.v=1 "-o=/tmp/testout"' .`,
		`go build -ldflags="all=-X main.v=1 '-o' /tmp/testout" .`,
		`go build -ldflags="all='-o=/tmp/testout'" .`,
		`go test -ldflags="-X main.v=1 '-o' /tmp/testout" ./...`,
		`go build -o "bin/app ; go build -o='bin/app" ; go build -o bin/app " ; pytest -k "test_a`,
		`pytest -k "test_a`, `go build -o "bin/app .`, `go test -run 'TestA ./...`, `pytest -k "a'b"`, `pytest -k a"b"`,
		"go build -C .. -o app .", "go test -C /tmp/evil ./...", "go test -C sub ./...",
		"go test -outputdir=/tmp/evil -coverprofile=cov.out ./...", "go test -cpuprofile=/tmp/cpu.out ./...",
		"go test -memprofile=../mem.out ./...", "go test -coverprofile=/tmp/cov.out ./...",
		"pytest --rootdir=/tmp/evil", "python -m pytest --confcutdir=/tmp/evil", "pytest --junitxml=/tmp/evil.xml",
		"pytest --basetemp=/tmp/evil", "pytest --rootdir /tmp/evil", "pytest -fp evil", "pytest -d", "pytest -f",
		// review483: short-flag clusters, escaping paths, -o inside -ldflags.
		"pytest -oaddopts=-pevil", "pytest -cevil.ini", "pytest -qo addopts=-pevil", "pytest -qoaddopts=-pevil",
		"pytest -vc evil.ini", "pytest -vcevil.ini", "pytest -qp evil", "pytest -qpevil", "pytest -p plugin",
		"pytest -o addopts=-pevil", "pytest -c evil.ini", "pytest --override-ini addopts=-pevil",
		"python -m pytest --override-ini=addopts=-pevil", "pytest --override addopts=-pevil", "pytest --ov addopts=x",
		"python -m pytest -oaddopts=-pevil", "python -m pytest -qpevil", "pytest '-c' evil.ini",
		"go build -o ~/x .", "go build -o ~runner/x .", "go build -o ../x .", "go test -c -o=../../usr/local/bin/go ./x",
		"go build -o sub/../../x .", "go build -o /abs/path", "go build -o='/abs/path' .", "go test --o=/abs/path ./x",
		"go build -o bin/app -o=/abs/path .", "go build -o C:/bin/app.exe .", "go test -c -o /usr/local/bin/go ./x",
		"go build -ldflags='-o /tmp/evil_out' .", "go build -ldflags=-o=/tmp/x .", "go test -ldflags='-o=/tmp/x' .",
		"go build -ldflags='all=-o /tmp/x' .", "go build -ldflags=-s -o=bin/app .", "go build -gcflags=-N .",
		// other code-loading or escaping inputs.
		"go test -exec=deploy ./...", "go test -overlay=o.json ./...", "go vet -vettool=./prog ./...",
		"go build -toolexec=./x .", "go test ./... -args -x", "go test -run TestA|TestB ./...", "go test -timeout=1x ./...",
		"go test /tmp/pkg", "go test ../other", "go test ~/pkg", "go test -mod=evil ./...", "go test -race=maybe ./...",
		"go build -o", "pytest -k", "pytest /tmp/tests", "pytest ../tests", "pytest ~/tests", "pytest -n evil",
		"pytest --cov=/tmp/x", "pytest --cov-report=xml:/tmp/x.xml", "pytest -K x", "pytest --cov -p evil", "python -m pytest --cov -p evil", "pytest --cov -c evil.ini", "pytest --cov --rootdir evil_dir", "pytest --cov --confcutdir evil_dir", "pytest --cov --basetemp evil_tmp", "pytest --cov --junitxml evil.xml", "pytest @/tmp/evil_args.txt", "python -m pytest @/tmp/evil_args.txt", "pytest @evil_args.txt", "pytest --cov=@evil", "Go test ./...", "go test -C sub ./...",
	}
	for _, script := range rejected {
		got := classifyRun(t, script)
		if got.EligibleForSavings() || got.Purpose != PurposeUnknown {
			t.Errorf("%q must fail closed: %+v", script, got)
		}
	}
}
