package target

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

type fakeClient struct {
	host        string
	profile     string
	workspaceID string
	authType    string
	curWID      int64
	curWIDErr   error
	appURLs     map[string]string
	appErr      error
	widCalls    int
	appCalls    int
}

func (f *fakeClient) Host() string                     { return f.host }
func (f *fakeClient) Profile() string                  { return f.profile }
func (f *fakeClient) WorkspaceID() string              { return f.workspaceID }
func (f *fakeClient) AuthType() string                 { return f.authType }
func (f *fakeClient) Authenticate(*http.Request) error { return nil }
func (f *fakeClient) Refresh() error                   { return nil }

func (f *fakeClient) CurrentWorkspaceID(context.Context) (int64, error) {
	f.widCalls++
	return f.curWID, f.curWIDErr
}

func (f *fakeClient) AppURL(_ context.Context, appName string) (string, error) {
	f.appCalls++
	if f.appErr != nil {
		return "", f.appErr
	}
	return f.appURLs[appName], nil
}

func TestResolveManagedServiceCachesWorkspaceID(t *testing.T) {
	fc := &fakeClient{
		host:     "https://dbc-abc.cloud.databricks.com",
		profile:  "DEFAULT",
		authType: "databricks-cli",
		curWID:   7474656193796088,
	}
	cache := NewCacheAt(filepath.Join(t.TempDir(), "cache.json"))
	r := &Resolver{
		NewClient: func(ClientConfig) (WorkspaceClient, error) { return fc, nil },
		Cache:     cache,
		Getenv:    func(string) string { return "" },
	}

	got, err := r.Resolve(context.Background(), Options{Service: "system.ai.genie_one_mcp"})
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	wantURL := "https://dbc-abc.cloud.databricks.com/ai-gateway/mcp-services/system.ai.genie_one_mcp?o=7474656193796088"
	if got.URL != wantURL {
		t.Fatalf("URL = %q, want %q", got.URL, wantURL)
	}
	if !got.UseAuth || got.Mode != "managed-service" {
		t.Fatalf("UseAuth=%v Mode=%q", got.UseAuth, got.Mode)
	}
	if fc.widCalls != 1 {
		t.Fatalf("widCalls = %d, want 1", fc.widCalls)
	}

	// Second call should hit XDG cache without calling CurrentWorkspaceID again.
	got2, err := r.Resolve(context.Background(), Options{Service: "system.ai.genie_one_mcp"})
	if err != nil {
		t.Fatalf("second Resolve() error = %v", err)
	}
	if got2.URL != wantURL || fc.widCalls != 1 {
		t.Fatalf("expected cache hit: URL=%q widCalls=%d", got2.URL, fc.widCalls)
	}

	// RefreshCache bypasses the cache.
	_, err = r.Resolve(context.Background(), Options{Service: "system.ai.genie_one_mcp", RefreshCache: true})
	if err != nil {
		t.Fatalf("refresh Resolve() error = %v", err)
	}
	if fc.widCalls != 2 {
		t.Fatalf("widCalls after refresh = %d, want 2", fc.widCalls)
	}
}

func TestResolveDatabricksApp(t *testing.T) {
	fc := &fakeClient{
		host:     "https://dbc-abc.cloud.databricks.com",
		profile:  "dev",
		authType: "databricks-cli",
		appURLs:  map[string]string{"my-mcp": "https://my-mcp-1234.aws.databricksapps.com/"},
	}
	cache := NewCacheAt(filepath.Join(t.TempDir(), "cache.json"))
	r := &Resolver{
		NewClient: func(ClientConfig) (WorkspaceClient, error) { return fc, nil },
		Cache:     cache,
		Getenv:    func(string) string { return "" },
	}

	got, err := r.Resolve(context.Background(), Options{App: "my-mcp"})
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	wantURL := "https://my-mcp-1234.aws.databricksapps.com/mcp"
	if got.URL != wantURL {
		t.Fatalf("URL = %q, want %q", got.URL, wantURL)
	}
	if got.Mode != "databricks-app" || !got.UseAuth {
		t.Fatalf("Mode=%q UseAuth=%v", got.Mode, got.UseAuth)
	}

	// Custom app-path and cached lookup.
	got2, err := r.Resolve(context.Background(), Options{App: "my-mcp", AppPath: "/v1/mcp"})
	if err != nil {
		t.Fatalf("second Resolve() error = %v", err)
	}
	if got2.URL != "https://my-mcp-1234.aws.databricksapps.com/v1/mcp" || fc.appCalls != 1 {
		t.Fatalf("URL=%q appCalls=%d", got2.URL, fc.appCalls)
	}
}

func TestResolveWorkspacePath(t *testing.T) {
	fc := &fakeClient{
		host:     "https://adb-1234567890123456.7.azuredatabricks.net",
		profile:  "azure",
		authType: "azure-cli",
	}
	r := &Resolver{
		NewClient: func(ClientConfig) (WorkspaceClient, error) { return fc, nil },
		Cache:     NewCacheAt(filepath.Join(t.TempDir(), "cache.json")),
		Getenv:    func(string) string { return "" },
	}

	got, err := r.Resolve(context.Background(), Options{
		Path:            "/api/2.0/mcp/functions/main/default",
		WithWorkspaceID: true,
	})
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	want := "https://adb-1234567890123456.7.azuredatabricks.net/api/2.0/mcp/functions/main/default?o=1234567890123456"
	if got.URL != want {
		t.Fatalf("URL = %q, want %q", got.URL, want)
	}
	if fc.widCalls != 0 {
		t.Fatalf("expected Azure host regex to avoid SDK CurrentWorkspaceID call, got %d", fc.widCalls)
	}
}

func TestResolveEnvURLOverridesServiceAndDisablesAuthOnLocalhost(t *testing.T) {
	clientCalled := false
	r := &Resolver{
		NewClient: func(ClientConfig) (WorkspaceClient, error) {
			clientCalled = true
			return nil, errors.New("should not construct SDK client for local URL without auth")
		},
		Cache: NewCacheAt(filepath.Join(t.TempDir(), "cache.json")),
		Getenv: func(k string) string {
			if k == EnvMCPURL {
				return "http://localhost:8080/api/2.1/unity-catalog/mcp/ontology"
			}
			return ""
		},
	}

	got, err := r.Resolve(context.Background(), Options{Service: "system.ai.genie_one_mcp"})
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if got.URL != "http://localhost:8080/api/2.1/unity-catalog/mcp/ontology" {
		t.Fatalf("URL = %q", got.URL)
	}
	if got.UseAuth || got.Mode != "local-url" || clientCalled {
		t.Fatalf("UseAuth=%v Mode=%q clientCalled=%v", got.UseAuth, got.Mode, clientCalled)
	}
}

func TestResolveValidationErrors(t *testing.T) {
	r := &Resolver{
		NewClient: func(ClientConfig) (WorkspaceClient, error) { return &fakeClient{}, nil },
		Cache:     NewCacheAt(filepath.Join(t.TempDir(), "cache.json")),
		Getenv:    func(string) string { return "" },
	}

	cases := []Options{
		{},
		{Service: "a", App: "b"},
		{URL: "ftp://bad"},
		{Service: "a", ForceAuth: true, NoAuth: true},
	}
	for i, tc := range cases {
		if _, err := r.Resolve(context.Background(), tc); err == nil {
			t.Fatalf("case %d: expected error for opts %+v", i, tc)
		}
	}
}

func TestNormalizeHostAndExtractWorkspaceID(t *testing.T) {
	hostCases := []struct {
		in   string
		want string
	}{
		{"dbc-123.cloud.databricks.com", "dbc-123.cloud.databricks.com"},
		{"https://dbc-123.cloud.databricks.com/", "dbc-123.cloud.databricks.com"},
		{"https://dbc-123.cloud.databricks.com/?o=999", "dbc-123.cloud.databricks.com"},
		{"http://localhost:8080/mcp", "localhost:8080"},
		{"   ", ""},
	}
	for _, tc := range hostCases {
		if got := NormalizeHost(tc.in); got != tc.want {
			t.Errorf("NormalizeHost(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	widCases := []struct {
		in   string
		want string
	}{
		{"https://dbc-123.cloud.databricks.com/?o=7474656193796088", "7474656193796088"},
		{"https://adb-1234567890123456.7.azuredatabricks.net", "1234567890123456"},
		{"ADB-42.0.AZUREDABRICKS.NET", ""},
		{"ADB-42.0.AZUREDATABRICKS.NET", "42"},
		{"https://dbc-123.cloud.databricks.com/?o=not-digits", ""},
		{"", ""},
	}
	for _, tc := range widCases {
		if got := ExtractWorkspaceIDFromHost(tc.in); got != tc.want {
			t.Errorf("ExtractWorkspaceIDFromHost(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestResolveExplicitURLAuthHeuristics(t *testing.T) {
	var clientCalls int
	fc := &fakeClient{host: "https://dbc.cloud.databricks.com", profile: "DEFAULT", authType: "pat"}
	r := &Resolver{
		NewClient: func(ClientConfig) (WorkspaceClient, error) {
			clientCalls++
			return fc, nil
		},
		Cache:  NewCacheAt(filepath.Join(t.TempDir(), "cache.json")),
		Getenv: func(string) string { return "" },
	}

	// Remote HTTPS URL enables auth by default.
	got, err := r.Resolve(context.Background(), Options{URL: "https://my-app.aws.databricksapps.com/mcp"})
	if err != nil {
		t.Fatalf("remote URL error = %v", err)
	}
	if !got.UseAuth || got.Mode != "custom-url" || clientCalls != 1 {
		t.Fatalf("remote URL: UseAuth=%v Mode=%q clientCalls=%d", got.UseAuth, got.Mode, clientCalls)
	}

	// --no-auth skips SDK client creation even for remote HTTPS URL.
	got, err = r.Resolve(context.Background(), Options{URL: "https://my-app.aws.databricksapps.com/mcp", NoAuth: true})
	if err != nil {
		t.Fatalf("remote --no-auth error = %v", err)
	}
	if got.UseAuth || clientCalls != 1 {
		t.Fatalf("remote --no-auth: UseAuth=%v clientCalls=%d", got.UseAuth, clientCalls)
	}

	// Localhost with --auth forces SDK auth on.
	got, err = r.Resolve(context.Background(), Options{URL: "http://127.0.0.1:8080/mcp", ForceAuth: true})
	if err != nil {
		t.Fatalf("local --auth error = %v", err)
	}
	if !got.UseAuth || got.Mode != "custom-url" || clientCalls != 2 {
		t.Fatalf("local --auth: UseAuth=%v Mode=%q clientCalls=%d", got.UseAuth, got.Mode, clientCalls)
	}
}

func TestResolvePathPreservesQueryParamsAndUndeployedAppFails(t *testing.T) {
	fc := &fakeClient{
		host:        "https://dbc-abc.cloud.databricks.com",
		workspaceID: "998877",
		appURLs:     map[string]string{"empty-app": ""},
	}
	r := &Resolver{
		NewClient: func(ClientConfig) (WorkspaceClient, error) { return fc, nil },
		Cache:     NewCacheAt(filepath.Join(t.TempDir(), "cache.json")),
		Getenv:    func(string) string { return "" },
	}

	got, err := r.Resolve(context.Background(), Options{
		Path:            "api/2.0/mcp/custom?foo=bar",
		WithWorkspaceID: true,
	})
	if err != nil {
		t.Fatalf("path with query error = %v", err)
	}
	want := "https://dbc-abc.cloud.databricks.com/api/2.0/mcp/custom?foo=bar&o=998877"
	if got.URL != want {
		t.Fatalf("URL = %q, want %q", got.URL, want)
	}

	if _, err := r.Resolve(context.Background(), Options{App: "empty-app"}); err == nil {
		t.Fatal("expected error for app with empty URL")
	}
}

func TestCorruptedCacheDegradesGracefully(t *testing.T) {
	badCachePath := filepath.Join(t.TempDir(), "corrupt.json")
	if err := os.WriteFile(badCachePath, []byte("{not valid json"), 0o600); err != nil {
		t.Fatal(err)
	}
	cache := NewCacheAt(badCachePath)
	if got := cache.GetWorkspaceID("dbc.cloud.databricks.com"); got != "" {
		t.Fatalf("expected empty workspace ID from corrupt cache, got %q", got)
	}
	cache.SetWorkspaceID("dbc.cloud.databricks.com", "12345")
	if got := cache.GetWorkspaceID("dbc.cloud.databricks.com"); got != "12345" {
		t.Fatalf("expected cache recovery after overwrite, got %q", got)
	}
}
