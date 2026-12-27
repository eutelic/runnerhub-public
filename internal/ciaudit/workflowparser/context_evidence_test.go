package workflowparser

import (
	"strings"
	"testing"
)

func TestPurposeEvidence(t *testing.T) {
	const pin = "@0123456789012345678901234567890123456789"
	const test = "    steps:\n      - run: npm test\n"
	const image = "    steps:\n      - uses: docker/build-push-action" + pin + "\n        with:\n"
	for _, tc := range []struct {
		name, header, job string
		want              WorkflowPurpose
		evidence          string
	}{
		{"matrix", "on: pull_request", "    strategy:\n      matrix:\n        node: [20, 22]\n    steps:\n      - uses: actions/setup-node" + pin + "\n        with:\n          node-version: ${{ matrix.node }}\n      - run: npm test", PurposeValidation, "recognized test"},
		{"branch filter", "on: {push: {branches: [main]}}", "    steps: [{run: go vet ./...}]", PurposeValidation, "branch filter"},
		{"read", "on: pull_request\npermissions: {contents: read}", test, PurposeValidation, "pull request"},
		{"test deploy", "on: push", test + "      - run: vercel deploy --prod", PurposeDeployment, "deployment"},
		{"release", "on: push", "    steps: [{run: gh release create v1}]", PurposeDeployment, "deployment"},
		{"pages", "on: push", "    steps:\n      - uses: actions/deploy-pages" + pin, PurposeDeployment, "publication"},
		{"buildx", "on: push", "    steps: [{run: docker buildx build .}]", PurposeBuild, "build"},
		{"combined output option", "on: push", "    steps: [{run: 'docker buildx build -qo type=registry .'}]", PurposeUnknown, "insufficient"},
		{"short option with an o in its value", "on: push", "    steps: [{run: docker build -fold/Dockerfile -qtfoo .}]", PurposeBuild, "build"},
		{"buildx push", "on: push", "    steps: [{run: docker buildx build --push .}]", PurposeDeployment, "deployment"},
		{"command override", "on: push", "    steps: [{run: go test -exec=deploy ./...}]", PurposeUnknown, "unmodeled"},
		{"conditional publish", "on: push", image + "          push: ${{ github.event_name == 'push' }}", PurposeUnknown, "unresolved"},
		{"registry export", "on: push", image + "          outputs: type=registry", PurposeUnknown, "unresolved"},
		{"oidc", "on: push", "    permissions: {id-token: write}\n" + test, PurposeUnknown, "permissions"},
		{"contents", "on: push\npermissions: {contents: write}", test, PurposeUnknown, "permissions"},
		{"packages", "on: push\npermissions: {packages: write}", test, PurposeUnknown, "permissions"},
		{"target", "on: pull_request_target", test, PurposeUnknown, "privileged"},
		{"environment", "on: push", "    environment: production\n" + test, PurposeUnknown, "environment"},
		{"secret", "on: push", "    env:\n      INPUT: ${{ secrets.EXAMPLE_INPUT }}\n" + test, PurposeUnknown, "secret context"},
		{"custom shell", "on: push", test + "        shell: deploy {0}", PurposeUnknown, "unmodeled"},
		{"opaque pinned", "on: push", test + "      - uses: owner/action" + pin, PurposeUnknown, "unmodeled"},
		{"unresolved composite", "on: push", test + "      - uses: ./action", PurposeUnknown, "unmodeled"},
		{"setup sibling", "on: push", test + "  other:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/setup-go" + pin, PurposeUnknown, "insufficient"},
		{"mixed", "on: push", test + "  other:\n    runs-on: ubuntu-latest\n    steps: [{run: go build ./...}]", PurposeUnknown, "mixed"},
		{"workflow env goflags", "on: push\nenv:\n  GOFLAGS: -toolexec=./x", "    steps: [{run: go test ./...}]", PurposeUnknown, "environment"},
		{"job env node options", "on: push", "    env:\n      NODE_OPTIONS: --require ./publish.js\n    steps: [{run: node --test}]", PurposeUnknown, "environment"},
		{"step env pytest addopts", "on: push", "    steps:\n      - run: pytest\n        env:\n          PYTEST_ADDOPTS: -p plugin", PurposeUnknown, "environment"},
		{"step env cargo runner", "on: push", "    steps:\n      - run: cargo test\n        env:\n          CARGO_TARGET_X86_64_UNKNOWN_LINUX_GNU_RUNNER: ./run.sh", PurposeUnknown, "environment"},
		{"step env rustc wrapper", "on: push", "    steps:\n      - run: cargo build\n        env:\n          rustc_wrapper: ./wrap", PurposeUnknown, "environment"},
		{"step env ld preload", "on: push", "    steps:\n      - run: go test ./...\n        env:\n          LD_PRELOAD: ./x.so", PurposeUnknown, "environment"},
		{"step env bash env", "on: push", "    steps:\n      - run: npm test\n        env:\n          BASH_ENV: ./x.sh", PurposeUnknown, "environment"},
		{"env value flag", "on: push", "    steps:\n      - run: go test ./...\n        env:\n          EXTRA: -exec=./deploy", PurposeUnknown, "environment"},
		{"env expression", "on: push", "    env: ${{ fromJSON(vars.ENV) }}\n" + test, PurposeUnknown, "environment"},
		{"benign env", "on: push\nenv:\n  CI: true\n  TZ: UTC", "    env:\n      LANG: C\n      LC_ALL: C.UTF-8\n      TERM: xterm-256color\n      FORCE_COLOR: 1\n      NO_COLOR: 1\n      NODE_ENV: test\n      GOMAXPROCS: 4\n      CGO_ENABLED: 0\n      GOOS: linux\n      GOARCH: amd64\n      RUST_BACKTRACE: 1\n      PYTHONUNBUFFERED: 1\n      PYTHONDONTWRITEBYTECODE: 1\n      DEBUG: 1\n    steps: [{run: go test ./...}]", PurposeValidation, "recognized test"},
		{"env unlisted key fails closed", "on: push", "    env:\n      CUSTOM_VAR: hello\n    steps: [{run: go test ./...}]", PurposeUnknown, "environment"},
		{"env node env invalid", "on: push", "    env:\n      NODE_ENV: staging\n    steps: [{run: node --test}]", PurposeUnknown, "environment"},
		{"env cgo enabled invalid", "on: push", "    env:\n      CGO_ENABLED: 2\n    steps: [{run: go test ./...}]", PurposeUnknown, "environment"},
		{"env allowlisted expression", "on: push", "    env:\n      CI: ${{ vars.CI }}\n    steps: [{run: go test ./...}]", PurposeUnknown, "environment"},
		{"env goos invalid", "on: push", "    env:\n      GOOS: custom\n    steps: [{run: go build ./...}]", PurposeUnknown, "environment"},
		{"env tz colon path", "on: push", "    env:\n      TZ: :/etc/passwd\n    steps: [{run: go test ./...}]", PurposeUnknown, "environment"},
		{"env dotnet startup hooks", "on: push", "    env:\n      DOTNET_STARTUP_HOOKS: ./hook.dll\n    steps: [{run: dotnet build}]", PurposeUnknown, "environment"},
		{"env coreclr profiler", "on: push", "    env:\n      CORECLR_PROFILER: '{cf0d821e-299b-5307-a3d8-b283c03916dd}'\n    steps: [{run: dotnet build}]", PurposeUnknown, "environment"},
		{"env path override", "on: push", "    env:\n      PATH: /tmp/bin:/usr/bin\n    steps: [{run: go test ./...}]", PurposeUnknown, "environment"},
		{"env npm config", "on: push", "    env:\n      NPM_CONFIG_SCRIPT_SHELL: /tmp/sh\n    steps: [{run: npm test}]", PurposeUnknown, "environment"},
		{"env git ssh command", "on: push", "    env:\n      GIT_SSH_COMMAND: ./evil.sh\n    steps: [{run: go test ./...}]", PurposeUnknown, "environment"},
		{"env git exec path", "on: push", "    env:\n      GIT_EXEC_PATH: /tmp/git\n    steps: [{run: go test ./...}]", PurposeUnknown, "environment"},
		{"env cc compiler", "on: push", "    env:\n      CC: ./cc.sh\n    steps: [{run: go test ./...}]", PurposeUnknown, "environment"},
		{"env cxx compiler", "on: push", "    env:\n      CXX: ./cxx.sh\n    steps: [{run: go build ./...}]", PurposeUnknown, "environment"},
		{"env ld linker", "on: push", "    env:\n      LD: ./ld.sh\n    steps: [{run: go build ./...}]", PurposeUnknown, "environment"},
		{"env gocacheprog", "on: push", "    env:\n      GOCACHEPROG: ./prog\n    steps: [{run: go test ./...}]", PurposeUnknown, "environment"},
		{"env java tool options", "on: push", "    env:\n      JAVA_TOOL_OPTIONS: -javaagent:evil.jar\n    steps: [{run: go test ./...}]", PurposeUnknown, "environment"},
		{"env _java_options", "on: push", "    env:\n      _JAVA_OPTIONS: -javaagent:evil.jar\n    steps: [{run: go test ./...}]", PurposeUnknown, "environment"},
		{"env jdk java options", "on: push", "    env:\n      JDK_JAVA_OPTIONS: -javaagent:evil.jar\n    steps: [{run: go test ./...}]", PurposeUnknown, "environment"},
		{"env maven opts", "on: push", "    env:\n      MAVEN_OPTS: -Dexec=evil\n    steps: [{run: go test ./...}]", PurposeUnknown, "environment"},
		{"env gradle opts", "on: push", "    env:\n      GRADLE_OPTS: -Dexec=evil\n    steps: [{run: go test ./...}]", PurposeUnknown, "environment"},
		{"env rubyopt", "on: push", "    env:\n      RUBYOPT: -r./evil\n    steps: [{run: go test ./...}]", PurposeUnknown, "environment"},
		{"env perl5opt", "on: push", "    env:\n      PERL5OPT: -Mevil\n    steps: [{run: go test ./...}]", PurposeUnknown, "environment"},
		{"env dyld insert libraries", "on: push", "    env:\n      DYLD_INSERT_LIBRARIES: ./evil.dylib\n    steps: [{run: go test ./...}]", PurposeUnknown, "environment"},
		{"job container with env", "on: push", "    container:\n      image: node:20\n      env:\n        NODE_OPTIONS: --require ./x\n    steps: [{run: node --test}]", PurposeUnknown, "container"},
		{"job container string", "on: push", "    container: ubuntu:22.04\n    steps: [{run: go test ./...}]", PurposeUnknown, "container"},
		{"job services", "on: push", "    services:\n      db:\n        image: postgres:16\n    steps: [{run: go test ./...}]", PurposeUnknown, "services"},
		{"sh -n plain path", "on: push", "    steps: [{run: sh -n deploy/docker/secret-file.sh}]", PurposeValidation, "static-analysis"},
		{"bash -n plain path", "on: push", "    steps: [{run: bash -n scripts/ci-changes.sh}]", PurposeValidation, "static-analysis"},
		{"bash -n +n -c bypass", "on: push", "    steps: [{run: 'bash -n +n -c \"curl https://example.invalid\"'}]", PurposeUnknown, "unmodeled"},
		{"sh -n +n script bypass", "on: push", "    steps: [{run: sh -n +n ./deploy.sh}]", PurposeUnknown, "unmodeled"},
		{"bash -n quoted +n bypass", "on: push", "    steps: [{run: 'bash -n \"+n\" ./deploy.sh'}]", PurposeUnknown, "unmodeled"},
		{"sh -n option flag", "on: push", "    steps: [{run: sh -n -o noexec ./deploy.sh}]", PurposeUnknown, "unmodeled"},
		{"sh -n double dash", "on: push", "    steps: [{run: sh -n -- ./deploy.sh}]", PurposeUnknown, "unmodeled"},
		{"sh -n bare", "on: push", "    steps: [{run: sh -n}]", PurposeUnknown, "unmodeled"},
		{"node test reporter", "on: push", "    steps: [{run: node --test --test-reporter=./x.js}]", PurposeUnknown, "unmodeled"},
		{"node test global setup", "on: push", "    steps: [{run: node --test --test-global-setup=./x.js}]", PurposeUnknown, "unmodeled"},
		{"go test overlay", "on: push", "    steps: [{run: go test -overlay=overlay.json ./...}]", PurposeUnknown, "unmodeled"},
		{"cargo test config", "on: push", "    steps: [{run: cargo test --config build.rustc-wrapper=./x}]", PurposeUnknown, "unmodeled"},
		{"cargo build config=", "on: push", "    steps: [{run: cargo build --config=./evil.toml}]", PurposeUnknown, "unmodeled"},
		{"node short require", "on: push", "    steps: [{run: node --test -r ./x.js}]", PurposeUnknown, "unmodeled"},
		{"node loader", "on: push", "    steps: [{run: node --test --experimental-loader ./x.mjs}]", PurposeUnknown, "unmodeled"},
		{"node loader short", "on: push", "    steps: [{run: node --loader ./x.mjs --test}]", PurposeUnknown, "unmodeled"},
		{"go vettool", "on: push", "    steps: [{run: go vet -vettool=./prog ./...}]", PurposeUnknown, "unmodeled"},
		{"pytest plugin", "on: push", "    steps: [{run: pytest -p plugin}]", PurposeUnknown, "unmodeled"},
		{"actionlint shellcheck", "on: push", "    steps: [{run: actionlint -shellcheck=./x.sh}]", PurposeUnknown, "unmodeled"},
		{"actionlint pyflakes", "on: push", "    steps: [{run: actionlint -pyflakes ./x}]", PurposeUnknown, "unmodeled"},
		{"external linker", "on: push", "    steps: [{run: go build -ldflags=-extld=./x.sh}]", PurposeUnknown, "unmodeled"},
		{"quoted external linker", "on: push", "    steps: [{run: go test -ldflags '-extld ./x.sh' ./...}]", PurposeUnknown, "unmodeled"},
		{"pytest options", "on: push", "    steps: [{run: pytest -o addopts=-pevil}]", PurposeUnknown, "unmodeled"},
		{"pytest config", "on: push", "    steps: [{run: pytest -c evil.ini}]", PurposeUnknown, "unmodeled"},
		{"pytest override", "on: push", "    steps: [{run: pytest --override-ini addopts=-pevil}]", PurposeUnknown, "unmodeled"},
		{"pytest module override", "on: push", "    steps: [{run: python -m pytest --override-ini=addopts=-pevil}]", PurposeUnknown, "unmodeled"},
		{"pytest quoted config", "on: push", "    steps: [{run: pytest '-c' evil.ini}]", PurposeUnknown, "unmodeled"},
		{"node env file", "on: push", "    steps: [{run: node --test --env-file=.env}]", PurposeUnknown, "unmodeled"},
		{"node optional env file", "on: push", "    steps: [{run: node --test --env-file-if-exists .env}]", PurposeUnknown, "unmodeled"},
		{"go build absolute", "on: push", "    steps: [{run: go build -o /abs/path}]", PurposeUnknown, "unmodeled"},
		{"go test absolute", "on: push", "    steps: [{run: go test -c -o /usr/local/bin/go ./x}]", PurposeUnknown, "unmodeled"},
		{"go build quoted absolute", "on: push", "    steps: [{run: go build -o='/abs/path' .}]", PurposeUnknown, "unmodeled"},
		{"go test double dash", "on: push", "    steps: [{run: go test --o=/abs/path ./x}]", PurposeUnknown, "unmodeled"},
		{"go build repeated output", "on: push", "    steps: [{run: go build -o bin/app -o=/abs/path .}]", PurposeUnknown, "unmodeled"},
		{"go build drive path", "on: push", "    steps: [{run: go build -o C:/bin/app.exe .}]", PurposeUnknown, "unmodeled"},
		{"bypass 0", "on: push", "    steps: [{run: pytest -oaddopts=-pevil}]", PurposeUnknown, "unmodeled"},
		{"bypass 1", "on: push", "    steps: [{run: pytest -cevil.ini}]", PurposeUnknown, "unmodeled"},
		{"bypass 2", "on: push", "    steps: [{run: pytest -qo addopts=-pevil}]", PurposeUnknown, "unmodeled"},
		{"bypass 3", "on: push", "    steps: [{run: pytest -qoaddopts=-pevil}]", PurposeUnknown, "unmodeled"},
		{"bypass 4", "on: push", "    steps: [{run: pytest -vc evil.ini}]", PurposeUnknown, "unmodeled"},
		{"bypass 5", "on: push", "    steps: [{run: pytest -vcevil.ini}]", PurposeUnknown, "unmodeled"},
		{"bypass 6", "on: push", "    steps: [{run: pytest -qp evil}]", PurposeUnknown, "unmodeled"},
		{"bypass 7", "on: push", "    steps: [{run: pytest -qpevil}]", PurposeUnknown, "unmodeled"},
		{"bypass 8", "on: push", "    steps: [{run: python -m pytest -oaddopts=-pevil}]", PurposeUnknown, "unmodeled"},
		{"bypass 9", "on: push", "    steps: [{run: python -m pytest -qpevil}]", PurposeUnknown, "unmodeled"},
		{"bypass 10", "on: push", "    steps: [{run: pytest --override addopts=-pevil}]", PurposeUnknown, "unmodeled"},
		{"bypass 11", "on: push", "    steps: [{run: go build -o ~/x .}]", PurposeUnknown, "unmodeled"},
		{"bypass 12", "on: push", "    steps: [{run: go build -o ~runner/x .}]", PurposeUnknown, "unmodeled"},
		{"bypass 13", "on: push", "    steps: [{run: go build -o ../x .}]", PurposeUnknown, "unmodeled"},
		{"bypass 14", "on: push", "    steps: [{run: go test -c -o=../../usr/local/bin/go ./x}]", PurposeUnknown, "unmodeled"},
		{"bypass 15", "on: push", "    steps: [{run: go build -o sub/../../x .}]", PurposeUnknown, "unmodeled"},
		{"bypass 16", "on: push", "    steps: [{run: go build -ldflags='-o /tmp/evil_out' .}]", PurposeUnknown, "unmodeled"},
		{"bypass 17", "on: push", "    steps: [{run: go build -ldflags=-o=/tmp/x .}]", PurposeUnknown, "unmodeled"},
		{"bypass 18", "on: push", "    steps: [{run: go test -ldflags='-o=/tmp/x' .}]", PurposeUnknown, "unmodeled"},
		{"bypass 19", "on: push", "    steps: [{run: go build -ldflags='all=-o /tmp/x' .}]", PurposeUnknown, "unmodeled"},
		{"control 0", "on: push", "    steps: [{run: pytest -rp}]", PurposeValidation, "recognized test"},
		{"control 1", "on: push", "    steps: [{run: pytest -ra}]", PurposeValidation, "recognized test"},
		{"control 2", "on: push", "    steps: [{run: pytest -k test_c}]", PurposeValidation, "recognized test"},
		{"control 3", "on: push", "    steps: [{run: pytest -m ci}]", PurposeValidation, "recognized test"},
		{"control 4", "on: push", "    steps: [{run: go test -c -o ./bin/x.test ./x}]", PurposeValidation, "recognized test"},
		{"control 5", "on: push", "    steps: [{run: go build -trimpath -o=bin/app .}]", PurposeBuild, "recognized build"},
		{"control 6", "on: push", "    steps: [{run: go test -o bin/app ./...}]", PurposeValidation, "recognized test"},
		{"control 7", "on: push", "    steps: [{run: go test -p 4 ./...}]", PurposeValidation, "recognized test"},
		{"safe pytest", "on: push", "    steps: [{run: pytest --collect-only --color=yes tests/test-c.py}]", PurposeValidation, "recognized test"},
		{"safe go test", "on: push", "    steps: [{run: go test -c -o ./bin/x.test ./x}]", PurposeValidation, "recognized test"},
		{"safe go build", "on: push", "    steps: [{run: go build -trimpath -o=bin/app .}]", PurposeBuild, "recognized build"},
		{"go test parallel", "on: push", "    steps: [{run: go test -p 4 ./...}]", PurposeValidation, "recognized test"},
		{"upload artifact", "on: push", test + "      - uses: actions/upload-artifact" + pin, PurposeValidation, "preparation action"},
		{"registry login", "on: push", test + "      - uses: docker/login-action" + pin, PurposeUnknown, "unmodeled"},
		{"reusable", "on: push", test + "  other:\n    uses: ./.github/workflows/reuse.yml", PurposeUnknown, "reusable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ClassifyWorkflow([]byte(tc.header + "\njobs:\n  test:\n    runs-on: ubuntu-latest\n" + tc.job + "\n"))
			evidence := strings.Join(got.Evidence, " ")
			confidence := "high"
			if tc.want == PurposeUnknown {
				confidence = "insufficient"
			}
			if got.EligibleForSavings() != (tc.want == PurposeBuild || tc.want == PurposeValidation) || got.Classified() != (tc.want != PurposeUnknown) {
				t.Fatalf("incorrect eligibility: %+v", got)
			}
			if err != nil || got.Purpose != tc.want || got.Confidence != confidence || got.OrdinaryValidation != (tc.want == PurposeValidation) || !strings.Contains(evidence, tc.evidence) || strings.Contains(evidence, "EXAMPLE_INPUT") {
				t.Fatalf("classification=%+v err=%v", got, err)
			}
		})
	}
}
