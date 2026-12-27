package main

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"testing"
)

func TestRunReportsJobsWithoutReceipts(t *testing.T) {
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	ledger := `{"repository":"acme/app","executions":[{"runId":1,"attempt":1,"jobId":2,"event":"pull_request"}]}`
	var out bytes.Buffer
	if err := run(context.Background(), []string{"-git-dir", dir, "-out", t.TempDir(), "-base-image", "x@sha256:" + strings.Repeat("0", 64)}, strings.NewReader(ledger), &out); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "0 receipts written") || !strings.Contains(got, "1 jobs without a receipt: the job did not run for a push") {
		t.Errorf("output = %q", got)
	}
}

func TestRunRejectsBadInput(t *testing.T) {
	for _, args := range [][]string{nil, {"-git-dir", "."}, {"-git-dir", ".", "-out", ".", "extra"}} {
		if err := run(context.Background(), args, strings.NewReader("{}"), &bytes.Buffer{}); err == nil {
			t.Errorf("arguments %q were accepted", args)
		}
	}
	if err := run(context.Background(), []string{"-git-dir", ".", "-out", "."}, strings.NewReader("not JSON"), &bytes.Buffer{}); err == nil {
		t.Error("a broken ledger was accepted")
	}
	if got := printable("a\x1b[2Jb"); got != "a?[2Jb" {
		t.Errorf("printable = %q", got)
	}
}
