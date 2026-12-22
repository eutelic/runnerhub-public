# Production Go complexity

CI uses gocyclo v0.6.0 across the repository, excluding `_test.go` files.
New production functions have a cyclomatic complexity ceiling of 30.

The measured legacy exceptions in `scripts/go-complexity-baseline.json` record
26 existing functions above that ceiling, measured when the gate was introduced. Each exception is keyed by package,
function, and source path, so line movement does not change its identity.
An exception permits its recorded score or lower; increases fail CI.
This debt remains open and is not a claim that those functions
meet the new-function standard.

When simplifying a legacy function, reduce its recorded ceiling in the same PR.
Remove its exception when its score is at most 30. Do not raise exceptions to
make CI pass. A new exception requires a documented review decision.

To inspect and validate the current production scores:

```sh
go run github.com/fzipp/gocyclo/cmd/gocyclo@v0.6.0 -ignore '_test\.go' . > /tmp/complexity.txt
python3 scripts/check-go-complexity.py < /tmp/complexity.txt
python3 -m unittest discover -s scripts -p 'test_go_complexity.py'
```
