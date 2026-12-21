package ccbridge

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"golang.org/x/crypto/nacl/box"
)

// Only these fields can cross the management boundary. The caller scope
// always comes from the private file, never from an HTTP request.
type Settings struct {
	Alias       string `json:"alias"`
	DisplayName string `json:"display_name"`
	Description string `json:"description"`
	Upstream    string `json:"upstream_model"`
	Vision      string `json:"vision_model"`
	Disabled    bool   `json:"disabled"`
}

type privateConfig struct {
	Settings
	Key        string `json:"api_key"`
	Scope      string `json:"caller_scope"`
	Revision   string `json:"-"`
	Generation string `json:"generation,omitempty"`
}

var (
	aliasPattern = regexp.MustCompile(`(?i)^(cc|ds)-[a-z0-9][a-z0-9._-]{0,60}$`)
	modelPattern = regexp.MustCompile(`^deepseek-[a-z0-9][a-z0-9._-]{0,110}$`)
	keyPattern   = regexp.MustCompile(`^cck_[A-Za-z0-9._~-]{12,512}$`)
	errSettings  = errors.New("invalid private route settings")
)

func configPath() string {
	if path := os.Getenv("CPA_CC_CONFIG"); path != "" {
		return path
	}
	return "/CLIProxyAPI/config/.cc-1214-sol"
}

func (s Settings) valid() bool {
	if strings.Contains(strings.ToLower(s.Alias+s.Upstream+s.DisplayName+s.Description), "cck_") {
		return false
	}
	if !aliasPattern.MatchString(s.Alias) || !modelPattern.MatchString(s.Upstream) ||
		(s.Vision != "gpt-6.2-sol" && s.Vision != "gpt-6.1-sol") {
		return false
	}
	return strings.TrimSpace(s.DisplayName) != "" && utf8.RuneCountInString(s.DisplayName) <= 80 &&
		utf8.RuneCountInString(s.Description) <= 240 && strings.IndexFunc(s.DisplayName+s.Description, unicode.IsControl) < 0
}

func readFile(path string) ([]byte, error) {
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0600 || st.Size() > maxFileBytes {
		return nil, errSettings
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errSettings
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !os.SameFile(st, info) || info.Mode().Perm() != 0600 {
		return nil, errSettings
	}
	data, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil || len(data) > maxFileBytes {
		return nil, errSettings
	}
	return data, nil
}

func readConfig(path string) (privateConfig, error) {
	data, err := readFile(path)
	if err != nil {
		return privateConfig{}, err
	}
	return legacyConfig(data)
}

func legacyConfig(data []byte) (privateConfig, error) {
	var cfg privateConfig
	cfg.Settings = Settings{Alias: Alias, DisplayName: "CC-1214-Sol", Description: Alias, Upstream: upstream, Vision: "gpt-6.2-sol"}
	if len(data) > 4096 || json.Unmarshal(data, &cfg) != nil || cfg.Key == "" || len(cfg.Scope) != 64 {
		return cfg, errSettings
	}
	if cfg.Vision == "" {
		cfg.Vision = "gpt-6.2-sol"
	}
	if !cfg.valid() {
		return cfg, errSettings
	}
	sum := sha256.Sum256(data)
	cfg.Revision = hex.EncodeToString(sum[:])
	return cfg, nil
}

type settingsLock struct {
	sync.Mutex
	public, secret *[32]byte
}

// The browser wraps a replacement using the gateway's per-process public key.
// Binding it to the loaded revision prevents stale forms replaying an old key.
func (s *settingsLock) unwrap(encoded, version string) (string, bool) {
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(data) < 56+box.Overhead || s.secret == nil {
		return "", false
	}
	plain, ok := box.Open(nil, data[56:], (*[24]byte)(data[32:56]), (*[32]byte)(data[:32]), s.secret)
	if !ok {
		return "", false
	}
	defer clear(plain)
	key, ok := strings.CutPrefix(string(plain), version+"\n")
	return key, ok && genericKey.MatchString(key)
}

// Keep only name digests separately from the credentials. Old conversations
// must stay private even when an operator revokes or renames the route.
func nameDigest(name string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(name)))
	return hex.EncodeToString(sum[:])
}

func readReservations(path string) (map[string]bool, error) {
	names := map[string]bool{}
	st, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return names, nil
	}
	if err != nil || !st.Mode().IsRegular() || st.Size() > 65536 {
		return nil, errSettings
	}
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &names) != nil || len(names) == 0 {
		return nil, errSettings
	}
	return names, nil
}

func storeReservations(path string, entries ...Settings) error {
	path += ".reserved"
	names, err := readReservations(path)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		names[nameDigest(entry.Alias)] = true
		names[nameDigest(entry.Upstream)] = true
	}
	data, err := json.Marshal(names)
	if err != nil || len(data) > 65536 {
		return errSettings
	}
	return atomicWrite(path, data, "")
}

func writeConfig(path string, cfg privateConfig) error {
	var generation [16]byte
	if _, err := rand.Read(generation[:]); err != nil {
		return err
	}
	cfg.Generation = hex.EncodeToString(generation[:])
	data, err := json.Marshal(cfg)
	if err != nil || len(data) > 4096 {
		return errSettings
	}
	return atomicWrite(path, data, cfg.Revision)
}

func atomicWrite(path string, data []byte, revision string) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".cc-update-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if revision != "" {
		old, err := readFile(path)
		sum := sha256.Sum256(old)
		if err != nil || hex.EncodeToString(sum[:]) != revision {
			return errSettings
		}
	}
	return os.Rename(f.Name(), path)
}

// Manage is registered only inside the authenticated management group.
// GET returns public fields only. PATCH never accepts a caller scope, URL
// or plaintext credential. No response contains submitted data on failure.
func (r *Route) Manage(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if r == nil || r.manager == nil || r.manager.HomeEnabled() {
		c.Status(404)
		return
	}
	if c.Request.URL.RawQuery != "" {
		c.Status(400)
		return
	}
	var patch struct {
		Settings
		Revision string `json:"revision"`
		KeyBox   string `json:"key_box"`
	}
	if c.Request.Method == http.MethodPatch {
		if c.ContentType() != "application/json" {
			c.Status(415)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 8193))
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err != nil || len(raw) > 8192 || !json.Valid(raw) || dec.Decode(&patch) != nil || !patch.valid() {
			c.Status(400)
			return
		}
	}
	r.lock.Lock()
	defer r.lock.Unlock()
	cfg, err := readConfig(r.path)
	if err != nil {
		if c.Request.Method == http.MethodPatch {
			c.Status(409)
			return
		}
		c.JSON(200, gin.H{"configured": false})
		return
	}
	if r.lock.secret == nil {
		r.lock.public, r.lock.secret, err = box.GenerateKey(rand.Reader)
		if err != nil {
			c.Status(500)
			return
		}
	}
	if c.Request.Method == http.MethodPatch {
		if patch.Revision != cfg.Revision {
			c.Status(http.StatusConflict)
			return
		}
		for _, name := range []string{patch.Alias, patch.Upstream} {
			if name != cfg.Alias && name != cfg.Upstream && len(registry.GetGlobalRegistry().GetModelProviders(name)) > 0 {
				c.JSON(422, gin.H{"error": "model_conflict"})
				return
			}
		}
		patch.DisplayName = strings.TrimSpace(patch.DisplayName)
		patch.Description = strings.TrimSpace(patch.Description)
		publicFields := patch.Alias + patch.Upstream + patch.DisplayName + patch.Description
		if strings.Contains(publicFields, cfg.Key) || strings.Contains(publicFields, cfg.Scope) {
			c.Status(400)
			return
		}
		previous := cfg.Settings
		cfg.Settings = patch.Settings
		if patch.KeyBox != "" {
			key, ok := r.lock.unwrap(patch.KeyBox, cfg.Revision)
			if !ok || !keyPattern.MatchString(key) || strings.Contains(publicFields, key) {
				c.JSON(400, gin.H{"error": "invalid_key_box"})
				return
			}
			cfg.Key = key
		}
		if err = storeReservations(r.path, previous, cfg.Settings); err != nil {
			c.Status(500)
			return
		}
		if err = writeConfig(r.path, cfg); err != nil {
			c.Status(409)
			return
		}
		cfg, err = readConfig(r.path)
		if err != nil {
			c.Status(500)
			return
		}
	}
	c.JSON(200, gin.H{"configured": true, "settings": cfg.Settings, "revision": cfg.Revision,
		"key_public": base64.StdEncoding.EncodeToString(r.lock.public[:]), "base_url": strings.TrimSuffix(endpoint, "/chat/completions"), "compat_alias": Alias})
}
