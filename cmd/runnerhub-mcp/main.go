package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		log.Printf("runnerhub-mcp: %v", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	command := "serve"
	if len(args) > 1 {
		return errors.New("usage: runnerhub-mcp [serve|login|doctor|version]")
	}
	if len(args) == 1 {
		command = args[0]
	}
	switch command {
	case "version", "--version":
		fmt.Println(version)
		return nil
	case "serve", "login", "doctor":
	default:
		return errors.New("usage: runnerhub-mcp [serve|login|doctor|version]")
	}
	cfg := mcpserver.Config{
		BaseURL:         env("RUNNERHUB_URL", "http://127.0.0.1:8080"),
		Token:           os.Getenv("RUNNERHUB_API_TOKEN"),
		Pair:            os.Getenv("RUNNERHUB_MCP_PAIR") == "true" || command == "login",
		AllowHTTP:       os.Getenv("RUNNERHUB_ALLOW_HTTP") == "true",
		CredentialsFile: os.Getenv("RUNNERHUB_MCP_CREDENTIALS_FILE"),
	}
	server, err := mcpserver.New(cfg)
	if err != nil {
		return err
	}
	switch command {
	case "login":
		return login(ctx, server)
	case "doctor":
		return doctor(ctx, server)
	default:
		return server.MCP().Run(ctx, &mcp.StdioTransport{})
	}
}

func login(ctx context.Context, server *mcpserver.Server) error {
	status, err := server.PairStatus(ctx)
	if err != nil {
		return fmt.Errorf("check RunnerHub pairing API: %w", err)
	}
	if status.PairingVersion < 2 {
		return errors.New("update the RunnerHub control plane before running one-click pairing")
	}
	status, err = server.RequestAccess(ctx, os.Getenv("RUNNERHUB_MCP_DEVICE_NAME"))
	if err != nil {
		return err
	}
	if status.Status == "pending" {
		fmt.Printf("Device code: %s\nApprove this device in RunnerHub:\n%s\n", status.Code, status.ApprovalURL)
		openBrowser(ctx, status.ApprovalURL)
		status, err = waitForApproval(ctx, server, status.ExpiresAt)
		if err != nil {
			return err
		}
	}
	status, err = server.RememberApproval(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("RunnerHub device access approved (%s).\n", status.Scope)
	return nil
}

func waitForApproval(ctx context.Context, server *mcpserver.Server, expires time.Time) (mcpserver.PairingStatus, error) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	deadline, cancel := context.WithDeadline(ctx, expires)
	defer cancel()
	for {
		select {
		case <-deadline.Done():
			if ctx.Err() != nil {
				return mcpserver.PairingStatus{}, ctx.Err()
			}
			return mcpserver.PairingStatus{}, errors.New("RunnerHub device request expired. Run login to request access again")
		case <-ticker.C:
			status, err := server.PairStatus(deadline)
			if err != nil {
				fmt.Fprintln(os.Stderr, "RunnerHub pairing status temporarily unavailable. Waiting for the API.")
				continue
			}
			switch status.Status {
			case "approved":
				return status, nil
			case "unregistered":
				return status, errors.New("RunnerHub device request was denied or expired")
			}
		}
	}
}

func openBrowser(ctx context.Context, target string) {
	if os.Getenv("RUNNERHUB_MCP_NO_BROWSER") == "true" {
		return
	}
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	} else if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return
	}
	// The link is printed even if the machine has no working browser.
	cmd := exec.CommandContext(ctx, opener, target)
	if err := cmd.Start(); err == nil {
		go func() { _ = cmd.Wait() }()
	}
}

func doctor(ctx context.Context, server *mcpserver.Server) error {
	status, err := server.PairStatus(ctx)
	if err != nil {
		return fmt.Errorf("RunnerHub API unreachable or incompatible: %w", err)
	}
	if status.PairingVersion < 2 {
		return errors.New("RunnerHub API is reachable. Update the control plane for one-click device pairing")
	}
	fmt.Printf("RunnerHub API reachable (pairing protocol %d)\n", status.PairingVersion)
	fmt.Printf("Device access: %s %s\n", status.Status, status.Scope)
	path, err := exec.LookPath("codex")
	if err != nil {
		return errors.New("codex CLI is not available on PATH")
	}
	cmd := exec.CommandContext(ctx, path, "mcp", "get", "runnerhub")
	if err := cmd.Run(); err != nil {
		return errors.New("RunnerHub is not registered with Codex")
	}
	fmt.Println("Codex registration: runnerhub")
	return nil
}

func env(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}
