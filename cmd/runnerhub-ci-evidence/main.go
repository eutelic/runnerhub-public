// Command runnerhub-ci-evidence writes CI Efficiency receipts from a job
// ledger on standard input and a local clone. See docs/CI_EVIDENCE.md.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"unicode"

	"github.com/eutelic/runnerhub/internal/cievidence"
)

const maxLedgerBytes = 64 << 20

func main() {
	log.SetFlags(0)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout); err != nil && !errors.Is(err, flag.ErrHelp) {
		log.Printf("runnerhub-ci-evidence: %v", err)
		stop()
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	flags := flag.NewFlagSet("runnerhub-ci-evidence", flag.ContinueOnError)
	gitDir := flags.String("git-dir", "", "clone or mirror of the repository that no CI job can write to")
	out := flags.String("out", "", "evidence directory, as set in RUNNERHUB_CI_EVIDENCE_DIR on the control plane")
	var baseImages []string
	flags.Func("base-image", "pinned base image that you checked for ONBUILD instructions and that has none (repeatable)", func(image string) error {
		baseImages = append(baseImages, image)
		return nil
	})
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *gitDir == "" || *out == "" || flags.NArg() > 0 {
		return errors.New("usage: runnerhub-ci-evidence -git-dir DIR -out DIR [-base-image NAME@sha256:DIGEST]... < executions.json")
	}
	data, err := io.ReadAll(io.LimitReader(stdin, maxLedgerBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxLedgerBytes {
		return errors.New("the job ledger is too large")
	}
	var ledger cievidence.Ledger
	if err := json.Unmarshal(data, &ledger); err != nil {
		return fmt.Errorf("read the job ledger: %w", err)
	}
	summary, err := cievidence.Produce(ctx, ledger, cievidence.Options{GitDir: *gitDir, EvidenceDir: *out, BaseImages: baseImages})
	fmt.Fprintf(stdout, "%s: %d receipts written, %d already present\n", ledger.Repository, summary.Written, summary.Existing)
	for _, reason := range slices.Sorted(maps.Keys(summary.Skipped)) {
		fmt.Fprintf(stdout, "  %d jobs without a receipt: %s\n", summary.Skipped[reason], printable(reason))
	}
	return err
}

// printable keeps file names from the repository from controlling a terminal.
func printable(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return '?'
	}, text)
}
