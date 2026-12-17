# `databricks-mcp-proxy`

Generic, zero-dependency **stdio ↔ Streamable HTTP MCP proxy** and Go library for connecting coding agents (Antigravity, Claude Code, Codex, Copilot, Cursor) to any Databricks-hosted MCP server using official **Databricks Unified Authentication** (`github.com/databricks/databricks-sdk-go`).

## Architecture

```mermaid
flowchart LR
    Agent["Coding Agent (stdio)"] --> Proxy["databricks-mcp-proxy (Go binary)"]
    Proxy --> SDK["databricks-sdk-go (Unified Auth, CurrentWorkspaceID, Apps.Get)"]
    Proxy -- "Streamable HTTP + Bearer + MCP-Protocol-Version" --> Gateway["Unity Gateway Managed MCP (/ai-gateway/mcp-services/<securable>)"]
    Proxy -- "Streamable HTTP + Bearer" --> App["Custom Databricks App (https://<app-url>/mcp)"]
    Proxy -- "Streamable HTTP + Bearer" --> WS["Workspace MCP Path (/api/2.0/mcp/...)"]
    Proxy -. "No auth on localhost" .-> Local["Local UC OSS (http://localhost:8080/...)"]
```

## Install

### Host Machine

```bash
curl -sSL https://raw.githubusercontent.com/armckinney/databricks-mcp-proxy/main/packaging/install.sh | bash
databricks-mcp-proxy version
```

Or with Go:

```bash
go install github.com/armckinney/databricks-mcp-proxy/cmd/databricks-mcp-proxy@latest
```

### Dev Container

Use the `databricks-mcp` Dev Container Feature from [`armckinney/containers`](https://github.com/armckinney/containers/tree/main/features/src/databricks-mcp).

## Usage

### Authenticate

For interactive development (U2M OAuth):

```bash
databricks auth login --host https://<WORKSPACE_HOST>
```

Because `databricks-mcp-proxy` uses `databricks-sdk-go` Unified Authentication, OAuth M2M (`DATABRICKS_CLIENT_ID` / `DATABRICKS_CLIENT_SECRET`), PAT (`DATABRICKS_TOKEN`), Azure CLI/MSI, GCP ADC, and AWS profiles also work automatically without extra configuration.

### Supported Targets

| Target Mode | Example Command |
| :--- | :--- |
| **Managed AI Gateway MCP Service** | `databricks-mcp-proxy serve --service system.ai.genie_one_mcp` |
| **Custom Databricks App MCP** | `databricks-mcp-proxy serve --app my-mcp-app --app-path /mcp` |
| **Workspace-Relative MCP Path** | `databricks-mcp-proxy serve --path /api/2.0/mcp/functions/main/default` |
| **Explicit / Local OSS URL** | `databricks-mcp-proxy serve --url http://localhost:8080/api/2.1/unity-catalog/mcp/ontology` |

Set `DATABRICKS_MCP_URL` at any time to override the endpoint without modifying `.mcp.json`.

### Preflight Check

```bash
databricks-mcp-proxy check --service system.ai.genie_one_mcp
```

### Example `.mcp.json`

```json
{
  "mcpServers": {
    "uo": {
      "command": "databricks-mcp-proxy",
      "args": [
        "serve",
        "--service",
        "system.ai.genie_one_mcp"
      ]
    }
  }
}
```

## Go Library Usage

Import `pkg/target` and `pkg/proxy` in Go programs:

```go
resolved, err := target.NewResolver().Resolve(ctx, target.Options{
    Service: "system.ai.genie_one_mcp",
})
if err != nil {
    return err
}
p := proxy.New(proxy.Options{
    URL:           resolved.URL,
    Authenticator: resolved.Client,
})
return p.Serve(ctx)
```

## Testing

```bash
# Unit tests only (integration tests skip automatically for CI/CD)
make test

# Binary subprocess integration tests against a local mock Unity Gateway
make test-integration

# Live Databricks workspace integration tests (requires authenticated profile)
make test-live
```
