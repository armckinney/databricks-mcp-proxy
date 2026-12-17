package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/armckinney/databricks-mcp-proxy/pkg/proxy"
	"github.com/armckinney/databricks-mcp-proxy/pkg/target"
)

var version = "dev"

type cliConfig struct {
	targetOpts      target.Options
	protocolVersion string
	timeout         time.Duration
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printRootUsage(stderr)
		return 2
	}

	cmd := args[0]
	rest := args[1:]

	switch cmd {
	case "serve":
		return runServe(rest, stdin, stdout, stderr)
	case "check":
		return runCheck(rest, stdout, stderr)
	case "version", "--version", "-version":
		_, _ = fmt.Fprintf(stdout, "databricks-mcp-proxy %s\n", version)
		return 0
	case "help", "-h", "--help":
		printRootUsage(stdout)
		return 0
	default:
		_, _ = fmt.Fprintf(stderr, "databricks-mcp-proxy: unknown command %q\n\n", cmd)
		printRootUsage(stderr)
		return 2
	}
}

func printRootUsage(w io.Writer) {
	_, _ = fmt.Fprintf(w, `databricks-mcp-proxy - Generic stdio-to-Streamable-HTTP MCP proxy with Databricks Unified Auth

Usage:
  databricks-mcp-proxy <command> [flags]

Commands:
  serve    Start the stdio <-> Streamable HTTP MCP proxy
  check    Validate Databricks auth and print the resolved MCP endpoint
  version  Print version information

Examples:
  # Managed AI Gateway MCP service (e.g., Unity Ontology / Genie One)
  databricks-mcp-proxy serve --service system.ai.genie_one_mcp

  # Custom MCP server hosted on a Databricks App
  databricks-mcp-proxy serve --app my-mcp-app --app-path /mcp

  # Workspace-relative MCP path (e.g., Unity Catalog Functions)
  databricks-mcp-proxy serve --path /api/2.0/mcp/functions/main/default

  # Explicit or local Unity Catalog OSS URL
  databricks-mcp-proxy serve --url http://localhost:8080/api/2.1/unity-catalog/mcp/ontology

Run "databricks-mcp-proxy <command> --help" for command-specific flags.
`)
}

func parseTargetFlags(name string, args []string, stderr io.Writer) (*cliConfig, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)

	cfg := &cliConfig{}
	fs.StringVar(&cfg.targetOpts.Service, "service", "", "Managed Unity Gateway MCP securable (e.g., system.ai.genie_one_mcp)")
	fs.StringVar(&cfg.targetOpts.App, "app", "", "Databricks App name hosting a custom MCP server")
	fs.StringVar(&cfg.targetOpts.AppPath, "app-path", target.DefaultAppMCPPath, "Path appended to the Databricks App URL (used with --app)")
	fs.StringVar(&cfg.targetOpts.Path, "path", "", "Workspace-relative MCP path (e.g., /api/2.0/mcp/functions/main/default)")
	fs.BoolVar(&cfg.targetOpts.WithWorkspaceID, "with-workspace-id", false, "Append ?o=<workspace_id> when using --path")
	fs.StringVar(&cfg.targetOpts.URL, "url", "", "Explicit http(s):// MCP endpoint URL (overridden by DATABRICKS_MCP_URL)")
	fs.StringVar(&cfg.targetOpts.Profile, "profile", "", "Databricks CLI config profile (defaults to DATABRICKS_CONFIG_PROFILE / DEFAULT)")
	fs.StringVar(&cfg.targetOpts.Host, "host", "", "Databricks workspace host override (defaults to DATABRICKS_HOST)")
	fs.StringVar(&cfg.targetOpts.WorkspaceID, "workspace-id", "", "Numeric workspace ID override (defaults to DATABRICKS_WORKSPACE_ID)")
	fs.BoolVar(&cfg.targetOpts.ForceAuth, "auth", false, "Force Databricks auth headers even on localhost URLs")
	fs.BoolVar(&cfg.targetOpts.NoAuth, "no-auth", false, "Disable Databricks auth headers")
	fs.BoolVar(&cfg.targetOpts.RefreshCache, "refresh-cache", false, "Ignore cached workspace ID and app URL")
	fs.StringVar(&cfg.protocolVersion, "protocol-version", strings.TrimSpace(os.Getenv("DATABRICKS_MCP_PROTOCOL_VERSION")), "Default MCP-Protocol-Version header (default "+proxy.DefaultProtocolVersion+")")
	fs.DurationVar(&cfg.timeout, "timeout", proxy.DefaultTimeout, "HTTP request timeout")

	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}
	return cfg, nil
}

func runCheck(args []string, stdout, stderr io.Writer) int {
	cfg, err := parseTargetFlags("check", args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	dbxPath, _ := exec.LookPath("databricks")
	if dbxPath == "" {
		dbxPath = "not found on PATH (only needed for `databricks auth login` U2M OAuth)"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	resolver := target.NewResolver()
	resolved, err := resolver.Resolve(ctx, cfg.targetOpts)
	if err != nil {
		_, _ = fmt.Fprintf(stdout, "databricks:   %s\n", dbxPath)
		_, _ = fmt.Fprintf(stderr, "config:       INVALID — %v\n", err)
		return 1
	}

	_, _ = fmt.Fprintf(stdout, "version:      %s\n", version)
	_, _ = fmt.Fprintf(stdout, "databricks:   %s\n", dbxPath)
	_, _ = fmt.Fprintf(stdout, "mode:         %s\n", resolved.Mode)
	_, _ = fmt.Fprintf(stdout, "url:          %s\n", resolved.URL)
	_, _ = fmt.Fprintf(stdout, "auth_enabled: %t\n", resolved.UseAuth)

	keys := make([]string, 0, len(resolved.Sources))
	for k := range resolved.Sources {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		_, _ = fmt.Fprintf(stdout, "%-14s%s\n", k+":", resolved.Sources[k])
	}
	return 0
}

func runServe(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	cfg, err := parseTargetFlags("serve", args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	resolveCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	resolved, err := target.NewResolver().Resolve(resolveCtx, cfg.targetOpts)
	cancel()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "databricks-mcp-proxy: %v\n", err)
		return 1
	}

	var auth proxy.Authenticator
	if resolved.UseAuth {
		auth = resolved.Client
	}

	p := proxy.New(proxy.Options{
		URL:             resolved.URL,
		Authenticator:   auth,
		ProtocolVersion: cfg.protocolVersion,
		Timeout:         cfg.timeout,
		Stdin:           stdin,
		Stdout:          stdout,
		Stderr:          stderr,
	})
	if err := p.Serve(ctx); err != nil {
		_, _ = fmt.Fprintf(stderr, "databricks-mcp-proxy: %v\n", err)
		return 1
	}
	return 0
}
