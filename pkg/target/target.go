package target

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/databricks/databricks-sdk-go"
	"github.com/databricks/databricks-sdk-go/service/apps"
)

const (
	// AIGatewayMCPPathPrefix is the Unity Gateway path prefix for Databricks-provided managed MCP services.
	AIGatewayMCPPathPrefix = "/ai-gateway/mcp-services/"
	// DefaultAppMCPPath is the conventional MCP mount path on custom Databricks Apps.
	DefaultAppMCPPath = "/mcp"
	// EnvMCPURL overrides the resolved MCP endpoint URL directly.
	EnvMCPURL = "DATABRICKS_MCP_URL"
)

var azureHostRe = regexp.MustCompile(`(?i)^adb-(\d+)\.\d+\.azuredatabricks\.net$`)

// WorkspaceClient abstracts the Databricks SDK WorkspaceClient for unified auth and discovery.
type WorkspaceClient interface {
	Host() string
	Profile() string
	WorkspaceID() string
	AuthType() string
	Authenticate(req *http.Request) error
	Refresh() error
	CurrentWorkspaceID(ctx context.Context) (int64, error)
	AppURL(ctx context.Context, appName string) (string, error)
}

// ClientConfig holds optional Databricks SDK configuration overrides.
type ClientConfig struct {
	Profile     string
	Host        string
	WorkspaceID string
}

// ClientFactory constructs a Databricks WorkspaceClient.
type ClientFactory func(cfg ClientConfig) (WorkspaceClient, error)

// Options configures target resolution for a Databricks MCP endpoint.
type Options struct {
	// Target selectors (mutually exclusive; DATABRICKS_MCP_URL env takes precedence).
	Service string // Managed AI Gateway MCP securable, e.g. "system.ai.genie_one_mcp"
	App     string // Custom Databricks App name
	AppPath string // Path appended to the Databricks App URL (default "/mcp")
	Path    string // Workspace-relative MCP path, e.g. "/api/2.0/mcp/functions/main/default"
	URL     string // Explicit http(s):// MCP endpoint URL

	// Optional modifiers and SDK overrides.
	WithWorkspaceID bool   // Append ?o=<workspace_id> when using --path
	Profile         string // Databricks CLI profile override (DATABRICKS_CONFIG_PROFILE)
	Host            string // Databricks workspace host override (DATABRICKS_HOST)
	WorkspaceID     string // Numeric workspace ID override (DATABRICKS_WORKSPACE_ID)
	ForceAuth       bool   // Force Databricks auth even on localhost URLs
	NoAuth          bool   // Disable Databricks auth headers
	RefreshCache    bool   // Ignore cached workspace ID / app URL
}

// Resolved holds the resolved MCP endpoint URL, auth handle, and provenance metadata.
type Resolved struct {
	URL     string
	Host    string
	Profile string
	Auth    string
	UseAuth bool
	Mode    string
	Sources map[string]string
	Client  WorkspaceClient
}

// Resolver resolves Databricks MCP target endpoints using the Databricks Go SDK and XDG cache.
type Resolver struct {
	NewClient ClientFactory
	Cache     *Cache
	Getenv    func(string) string
}

// NewResolver returns a Resolver backed by the official Databricks SDK for Go.
func NewResolver() *Resolver {
	return &Resolver{
		NewClient: NewSDKClient,
		Cache:     NewCache(os.Getenv),
		Getenv:    os.Getenv,
	}
}

// Resolve computes the final MCP Streamable HTTP endpoint URL and auth client.
func (r *Resolver) Resolve(ctx context.Context, opts Options) (*Resolved, error) {
	if opts.ForceAuth && opts.NoAuth {
		return nil, errors.New("--auth and --no-auth cannot both be set")
	}

	getenv := r.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	factory := r.NewClient
	if factory == nil {
		factory = NewSDKClient
	}
	cache := r.Cache
	if cache == nil {
		cache = NewCache(getenv)
	}

	// DATABRICKS_MCP_URL takes top precedence so any plugin/harness config can be redirected cleanly.
	envURL := strings.TrimSpace(getenv(EnvMCPURL))
	if envURL != "" {
		return r.resolveExplicitURL(envURL, "env ("+EnvMCPURL+")", opts, factory, getenv)
	}

	selected := 0
	if strings.TrimSpace(opts.Service) != "" {
		selected++
	}
	if strings.TrimSpace(opts.App) != "" {
		selected++
	}
	if strings.TrimSpace(opts.Path) != "" {
		selected++
	}
	if strings.TrimSpace(opts.URL) != "" {
		selected++
	}
	if selected == 0 {
		return nil, errors.New("one target is required: --service, --app, --path, --url, or DATABRICKS_MCP_URL")
	}
	if selected > 1 {
		return nil, errors.New("specify only one of --service, --app, --path, or --url")
	}

	if u := strings.TrimSpace(opts.URL); u != "" {
		return r.resolveExplicitURL(u, "flag (--url)", opts, factory, getenv)
	}

	client, err := factory(ClientConfig{
		Profile:     strings.TrimSpace(opts.Profile),
		Host:        strings.TrimSpace(opts.Host),
		WorkspaceID: strings.TrimSpace(opts.WorkspaceID),
	})
	if err != nil {
		return nil, fmt.Errorf("initialize Databricks SDK client: %w (run `databricks auth login --host https://<WORKSPACE_HOST>` or configure Databricks Unified Auth)", err)
	}

	rawHost := strings.TrimSpace(client.Host())
	host := NormalizeHost(rawHost)
	if host == "" {
		return nil, errors.New("could not determine Databricks workspace host (run `databricks auth login --host https://<WORKSPACE_HOST>` or set DATABRICKS_HOST)")
	}

	useAuth := !opts.NoAuth
	sources := map[string]string{
		"host": host,
	}
	if p := strings.TrimSpace(client.Profile()); p != "" {
		sources["profile"] = p
	}
	if at := strings.TrimSpace(client.AuthType()); at != "" {
		sources["auth"] = at
	}

	if svc := strings.TrimSpace(opts.Service); svc != "" {
		wid, widSrc, err := r.resolveWorkspaceID(ctx, client, host, rawHost, opts, cache)
		if err != nil {
			return nil, err
		}
		sources["service"] = svc
		sources["workspace_id"] = fmt.Sprintf("%s (%s)", wid, widSrc)
		endpoint := fmt.Sprintf("https://%s%s%s?o=%s", host, AIGatewayMCPPathPrefix, strings.TrimPrefix(svc, "/"), wid)
		return &Resolved{
			URL:     endpoint,
			Host:    host,
			Profile: client.Profile(),
			Auth:    client.AuthType(),
			UseAuth: useAuth,
			Mode:    "managed-service",
			Sources: sources,
			Client:  client,
		}, nil
	}

	if appName := strings.TrimSpace(opts.App); appName != "" {
		appURL, appSrc, err := r.resolveAppURL(ctx, client, host, appName, opts.RefreshCache, cache)
		if err != nil {
			return nil, err
		}
		appPath := strings.TrimSpace(opts.AppPath)
		if appPath == "" {
			appPath = DefaultAppMCPPath
		}
		endpoint, err := joinURLPath(appURL, appPath)
		if err != nil {
			return nil, err
		}
		sources["app"] = fmt.Sprintf("%s (%s)", appName, appSrc)
		return &Resolved{
			URL:     endpoint,
			Host:    host,
			Profile: client.Profile(),
			Auth:    client.AuthType(),
			UseAuth: useAuth,
			Mode:    "databricks-app",
			Sources: sources,
			Client:  client,
		}, nil
	}

	// Workspace-relative MCP path.
	wsPath := strings.TrimSpace(opts.Path)
	if !strings.HasPrefix(wsPath, "/") {
		wsPath = "/" + wsPath
	}
	endpoint := fmt.Sprintf("https://%s%s", host, wsPath)
	if opts.WithWorkspaceID {
		wid, widSrc, err := r.resolveWorkspaceID(ctx, client, host, rawHost, opts, cache)
		if err != nil {
			return nil, err
		}
		sources["workspace_id"] = fmt.Sprintf("%s (%s)", wid, widSrc)
		sep := "?"
		if strings.Contains(endpoint, "?") {
			sep = "&"
		}
		endpoint = fmt.Sprintf("%s%so=%s", endpoint, sep, wid)
	}
	sources["path"] = wsPath
	return &Resolved{
		URL:     endpoint,
		Host:    host,
		Profile: client.Profile(),
		Auth:    client.AuthType(),
		UseAuth: useAuth,
		Mode:    "workspace-path",
		Sources: sources,
		Client:  client,
	}, nil
}

func (r *Resolver) resolveExplicitURL(
	rawURL, urlSource string,
	opts Options,
	factory ClientFactory,
	getenv func(string) string,
) (*Resolved, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("invalid MCP URL %q: expected an http(s):// URL", rawURL)
	}

	isLocal := isLocalHost(parsed.Hostname())
	explicitProfile := strings.TrimSpace(opts.Profile) != "" || strings.TrimSpace(getenv("DATABRICKS_CONFIG_PROFILE")) != ""

	useAuth := !isLocal || explicitProfile
	if opts.ForceAuth {
		useAuth = true
	}
	if opts.NoAuth {
		useAuth = false
	}

	sources := map[string]string{
		"url": urlSource,
	}

	var client WorkspaceClient
	if useAuth {
		client, err = factory(ClientConfig{
			Profile:     strings.TrimSpace(opts.Profile),
			Host:        strings.TrimSpace(opts.Host),
			WorkspaceID: strings.TrimSpace(opts.WorkspaceID),
		})
		if err != nil {
			return nil, fmt.Errorf("initialize Databricks SDK client for %s: %w", rawURL, err)
		}
		if p := strings.TrimSpace(client.Profile()); p != "" {
			sources["profile"] = p
		}
		if at := strings.TrimSpace(client.AuthType()); at != "" {
			sources["auth"] = at
		}
	}

	mode := "custom-url"
	if isLocal && !useAuth {
		mode = "local-url"
	}

	profile := ""
	authType := ""
	if client != nil {
		profile = client.Profile()
		authType = client.AuthType()
	}

	return &Resolved{
		URL:     rawURL,
		Host:    parsed.Host,
		Profile: profile,
		Auth:    authType,
		UseAuth: useAuth,
		Mode:    mode,
		Sources: sources,
		Client:  client,
	}, nil
}

func (r *Resolver) resolveWorkspaceID(
	ctx context.Context,
	client WorkspaceClient,
	host, rawHost string,
	opts Options,
	cache *Cache,
) (string, string, error) {
	if wid := strings.TrimSpace(opts.WorkspaceID); wid != "" {
		return wid, "flag (--workspace-id)", nil
	}
	if wid := strings.TrimSpace(client.WorkspaceID()); wid != "" {
		return wid, "databricks SDK config", nil
	}
	if wid := ExtractWorkspaceIDFromHost(rawHost); wid != "" {
		return wid, "host URL", nil
	}
	if !opts.RefreshCache {
		if wid := cache.GetWorkspaceID(host); wid != "" {
			return wid, fmt.Sprintf("cache (%s)", cache.Path()), nil
		}
	}

	widNum, err := client.CurrentWorkspaceID(ctx)
	if err != nil || widNum <= 0 {
		if err != nil {
			return "", "", fmt.Errorf("resolve workspace ID for %q: %w (set --workspace-id or DATABRICKS_WORKSPACE_ID)", host, err)
		}
		return "", "", fmt.Errorf("could not determine workspace ID for %q (set --workspace-id or DATABRICKS_WORKSPACE_ID)", host)
	}
	wid := strconv.FormatInt(widNum, 10)
	cache.SetWorkspaceID(host, wid)
	return wid, "databricks SDK CurrentWorkspaceID", nil
}

func (r *Resolver) resolveAppURL(
	ctx context.Context,
	client WorkspaceClient,
	host, appName string,
	refreshCache bool,
	cache *Cache,
) (string, string, error) {
	if !refreshCache {
		if cached := cache.GetAppURL(host, appName); cached != "" {
			return cached, fmt.Sprintf("cache (%s)", cache.Path()), nil
		}
	}
	appURL, err := client.AppURL(ctx, appName)
	if err != nil {
		return "", "", fmt.Errorf("resolve Databricks App %q: %w", appName, err)
	}
	appURL = strings.TrimSpace(appURL)
	if appURL == "" {
		return "", "", fmt.Errorf("Databricks App %q has no deployed URL yet", appName)
	}
	cache.SetAppURL(host, appName, appURL)
	return appURL, "databricks SDK Apps.Get", nil
}

// NormalizeHost returns bare `hostname[:port]` from either a hostname or full URL.
func NormalizeHost(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	return strings.TrimRight(u.Host, "/")
}

// ExtractWorkspaceIDFromHost parses `?o=<id>` or Azure `adb-<id>` from a workspace host/URL.
func ExtractWorkspaceIDFromHost(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	if o := strings.TrimSpace(u.Query().Get("o")); isDigits(o) {
		return o
	}
	if m := azureHostRe.FindStringSubmatch(u.Hostname()); len(m) == 2 {
		return m[1]
	}
	return ""
}

func isLocalHost(hostname string) bool {
	h := strings.ToLower(strings.TrimSpace(hostname))
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

func joinURLPath(baseURL, suffix string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("invalid base URL %q", baseURL)
	}
	s := strings.TrimSpace(suffix)
	if s == "" || s == "/" {
		return u.String(), nil
	}
	if !strings.HasPrefix(s, "/") {
		s = "/" + s
	}
	u.Path = strings.TrimRight(u.Path, "/") + s
	return u.String(), nil
}

// sdkWorkspaceClient wraps the official Databricks Go SDK WorkspaceClient with thread-safe refresh.
type sdkWorkspaceClient struct {
	mu     sync.RWMutex
	cfg    ClientConfig
	client *databricks.WorkspaceClient
}

// NewSDKClient creates a WorkspaceClient backed by github.com/databricks/databricks-sdk-go.
func NewSDKClient(cfg ClientConfig) (WorkspaceClient, error) {
	w, err := buildSDKClient(cfg)
	if err != nil {
		return nil, err
	}
	return &sdkWorkspaceClient{cfg: cfg, client: w}, nil
}

func buildSDKClient(cfg ClientConfig) (*databricks.WorkspaceClient, error) {
	sdkCfg := &databricks.Config{
		Profile:     cfg.Profile,
		Host:        cfg.Host,
		WorkspaceID: cfg.WorkspaceID,
	}
	w, err := databricks.NewWorkspaceClient(sdkCfg)
	if err != nil {
		return nil, err
	}
	if err := w.Config.EnsureResolved(); err != nil {
		return nil, err
	}
	return w, nil
}

func (s *sdkWorkspaceClient) current() *databricks.WorkspaceClient {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.client
}

func (s *sdkWorkspaceClient) Host() string        { return s.current().Config.CanonicalHostName() }
func (s *sdkWorkspaceClient) Profile() string     { return s.current().Config.Profile }
func (s *sdkWorkspaceClient) WorkspaceID() string { return s.current().Config.WorkspaceID }
func (s *sdkWorkspaceClient) AuthType() string    { return s.current().Config.AuthType }

func (s *sdkWorkspaceClient) Authenticate(req *http.Request) error {
	return s.current().Config.Authenticate(req)
}

func (s *sdkWorkspaceClient) Refresh() error {
	w, err := buildSDKClient(s.cfg)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.client = w
	s.mu.Unlock()
	return nil
}

func (s *sdkWorkspaceClient) CurrentWorkspaceID(ctx context.Context) (int64, error) {
	return s.current().CurrentWorkspaceID(ctx)
}

func (s *sdkWorkspaceClient) AppURL(ctx context.Context, appName string) (string, error) {
	app, err := s.current().Apps.Get(ctx, apps.GetAppRequest{Name: appName})
	if err != nil {
		return "", err
	}
	return app.Url, nil
}
