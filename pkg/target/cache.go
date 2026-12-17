package target

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

const (
	cacheDirName  = "databricks-mcp-proxy"
	cacheFileName = "cache.json"
)

type cacheData struct {
	Workspaces map[string]string `json:"workspaces,omitempty"`
	Apps       map[string]string `json:"apps,omitempty"`
}

// Cache stores non-secret workspace metadata (host -> workspace ID, host/app -> app URL).
type Cache struct {
	path string
}

// NewCache returns a Cache backed by `$XDG_CACHE_HOME/databricks-mcp-proxy/cache.json`
// (or `~/.cache/databricks-mcp-proxy/cache.json`).
func NewCache(getenv func(string) string) *Cache {
	if getenv == nil {
		getenv = os.Getenv
	}
	base := strings.TrimSpace(getenv("XDG_CACHE_HOME"))
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return &Cache{}
		}
		base = filepath.Join(home, ".cache")
	}
	return &Cache{path: filepath.Join(base, cacheDirName, cacheFileName)}
}

// NewCacheAt returns a Cache pointing to an explicit file path (primarily for testing).
func NewCacheAt(path string) *Cache {
	return &Cache{path: path}
}

// Path returns the resolved cache file path.
func (c *Cache) Path() string {
	if c == nil {
		return ""
	}
	return c.path
}

// GetWorkspaceID looks up a cached numeric workspace ID for host.
func (c *Cache) GetWorkspaceID(host string) string {
	data := c.load()
	val := strings.TrimSpace(data.Workspaces[host])
	if !isDigits(val) {
		return ""
	}
	return val
}

// SetWorkspaceID best-effort persists the non-secret host -> workspace ID mapping (mode 0600).
func (c *Cache) SetWorkspaceID(host, workspaceID string) {
	if c == nil || c.path == "" || host == "" || !isDigits(workspaceID) {
		return
	}
	data := c.load()
	if data.Workspaces == nil {
		data.Workspaces = make(map[string]string)
	}
	data.Workspaces[host] = workspaceID
	c.save(data)
}

// GetAppURL looks up a cached Databricks App base URL for host + appName.
func (c *Cache) GetAppURL(host, appName string) string {
	data := c.load()
	return strings.TrimSpace(data.Apps[appCacheKey(host, appName)])
}

// SetAppURL best-effort persists the non-secret host/app -> URL mapping (mode 0600).
func (c *Cache) SetAppURL(host, appName, appURL string) {
	if c == nil || c.path == "" || host == "" || appName == "" || strings.TrimSpace(appURL) == "" {
		return
	}
	data := c.load()
	if data.Apps == nil {
		data.Apps = make(map[string]string)
	}
	data.Apps[appCacheKey(host, appName)] = strings.TrimSpace(appURL)
	c.save(data)
}

func appCacheKey(host, appName string) string {
	return host + "/" + appName
}

func (c *Cache) load() cacheData {
	if c == nil || c.path == "" {
		return cacheData{}
	}
	raw, err := os.ReadFile(c.path)
	if err != nil {
		return cacheData{}
	}
	var data cacheData
	if err := json.Unmarshal(raw, &data); err != nil {
		return cacheData{}
	}
	return data
}

func (c *Cache) save(data cacheData) {
	if c == nil || c.path == "" {
		return
	}
	dir := filepath.Dir(c.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	raw, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return
	}
	raw = append(raw, '\n')
	tmp := c.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, c.path)
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
