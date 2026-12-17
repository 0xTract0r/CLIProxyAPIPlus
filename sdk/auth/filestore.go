package auth

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/json"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// PluginAuthParser parses auth JSON owned by plugin providers.
type PluginAuthParser interface {
	ParseAuth(context.Context, pluginapi.AuthParseRequest) (*cliproxyauth.Auth, bool, error)
}

// PluginMultiAuthParser expands one auth JSON payload into multiple plugin auth records.
// Returning handled=true with an empty slice means the plugin intentionally suppresses built-in parsing.
type PluginMultiAuthParser interface {
	ParseAuths(context.Context, pluginapi.AuthParseRequest) ([]*cliproxyauth.Auth, bool, error)
}

type pluginAuthParserHolder struct {
	parser PluginAuthParser
}

var pluginAuthParserValue atomic.Value

// RegisterPluginAuthParser registers the current plugin auth parser.
func RegisterPluginAuthParser(parser PluginAuthParser) {
	pluginAuthParserValue.Store(pluginAuthParserHolder{parser: parser})
}

func currentPluginAuthParser() PluginAuthParser {
	value := pluginAuthParserValue.Load()
	if value == nil {
		return nil
	}
	holder, ok := value.(pluginAuthParserHolder)
	if !ok {
		return nil
	}
	return holder.parser
}

// FileTokenStore persists token records and auth metadata using the filesystem as backing storage.
type FileTokenStore struct {
	mu      sync.Mutex
	dirLock sync.RWMutex
	baseDir string
}

// NewFileTokenStore creates a token store that saves credentials to disk through the
// TokenStorage implementation embedded in the token record.
func NewFileTokenStore() *FileTokenStore {
	return &FileTokenStore{}
}

// SetBaseDir updates the default directory used for auth JSON persistence when no explicit path is provided.
func (s *FileTokenStore) SetBaseDir(dir string) {
	s.dirLock.Lock()
	s.baseDir = strings.TrimSpace(dir)
	s.dirLock.Unlock()
}

// Save persists token storage and metadata to the resolved auth file path.
func (s *FileTokenStore) Save(ctx context.Context, auth *cliproxyauth.Auth) (string, error) {
	if auth == nil {
		return "", fmt.Errorf("auth filestore: auth is nil")
	}
	cliproxyauth.NormalizeCredentialMetadata(auth.Metadata)
	if errWeight := cliproxyauth.ValidateAuthWeight(auth); errWeight != nil {
		return "", fmt.Errorf("auth filestore: %w", errWeight)
	}

	path, err := s.resolveAuthPath(auth)
	if err != nil {
		return "", err
	}
	if path == "" {
		return "", fmt.Errorf("auth filestore: missing file path attribute for %s", auth.ID)
	}

	// Runtime updates must not recreate a disabled credential whose source file
	// was deliberately removed. Login and migration callers explicitly mark the
	// save when creating a missing disabled credential is intentional.
	if auth.Disabled && !cliproxyauth.HasAuthCreationIntent(ctx) {
		if _, statErr := os.Stat(path); os.IsNotExist(statErr) {
			return "", nil
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err = os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("auth filestore: create dir failed: %w", err)
	}

	// Snapshot the current on-disk auth JSON before overwriting it, keeping a rolling
	// window of the most recent versions for recovery. Snapshotting is best-effort:
	// a snapshot failure must never block persisting the new auth state.
	snapshotAuthFileHistory(path)

	// metadataSetter is a private interface for TokenStorage implementations that support metadata injection.
	type metadataSetter interface {
		SetMetadata(map[string]any)
	}

	if handled, errCodex := cliproxyauth.PersistCodexAuthFile(ctx, path, auth); handled {
		if errCodex != nil {
			return "", errCodex
		}
	} else {
		switch {
		case auth.Storage != nil:
			if auth.Metadata == nil {
				auth.Metadata = make(map[string]any)
			}
			auth.Metadata["disabled"] = auth.Disabled
			if setter, ok := auth.Storage.(metadataSetter); ok {
				setter.SetMetadata(auth.Metadata)
			}
			if err = auth.Storage.SaveTokenToFile(path); err != nil {
				return "", err
			}
		case auth.Metadata != nil:
			// MERGE-DECISION: 保 fork writeFileAtomic 原子写（refresh token 防截断/防旧快照覆盖），采上游 PersistCodexAuthFile 外壳 + jsonEqual dedup
			auth.Metadata["disabled"] = auth.Disabled
			raw, errMarshal := json.Marshal(auth.Metadata)
			if errMarshal != nil {
				return "", fmt.Errorf("auth filestore: marshal metadata failed: %w", errMarshal)
			}
			if existing, errRead := os.ReadFile(path); errRead == nil {
				if jsonEqual(existing, raw) {
					break
				}
			} else if !os.IsNotExist(errRead) {
				return "", fmt.Errorf("auth filestore: read existing failed: %w", errRead)
			}
			// Atomic write: a refresh token is high-value state that may require manual
			// re-auth if lost, so an interrupted write must never truncate or leave a
			// half-written auth file. Write to a temp file in the same directory, fsync,
			// then rename over the target. On any failure the previous file is intact.
			if errWrite := writeFileAtomic(path, raw, 0o600); errWrite != nil {
				return "", fmt.Errorf("auth filestore: write file failed: %w", errWrite)
			}
		default:
			return "", fmt.Errorf("auth filestore: nothing to persist for %s", auth.ID)
		}
	}

	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	auth.Attributes[cliproxyauth.AttributePath] = path
	auth.Attributes[cliproxyauth.AttributeSource] = path
	auth.Attributes[cliproxyauth.AttributeSourceBackend] = cliproxyauth.AuthSourceFile

	if strings.TrimSpace(auth.FileName) == "" {
		auth.FileName = auth.ID
	}

	return path, nil
}

// authFileHistoryDirName is the per-auth-directory subfolder that stores rolling
// whole-file snapshots of auth JSON before each write.
const authFileHistoryDirName = ".history"

// authFileHistoryKeep is the number of most recent whole-file snapshots retained
// per auth file. Older snapshots beyond this window are pruned.
const authFileHistoryKeep = 7

// snapshotAuthFileHistory copies the current contents of an auth JSON file into a
// permission-tightened history subdirectory before it is overwritten, keeping the
// most recent authFileHistoryKeep snapshots and pruning older ones. It is
// best-effort: any error is ignored so it never blocks persisting auth state. A
// snapshot is only taken when the target file already exists and is non-empty.
func snapshotAuthFileHistory(path string) {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return
	}

	baseName := filepath.Base(path)
	historyDir := filepath.Join(filepath.Dir(path), authFileHistoryDirName)
	if errMk := os.MkdirAll(historyDir, 0o700); errMk != nil {
		return
	}

	// Snapshot name encodes the source file and a high-resolution timestamp so the
	// lexical order matches chronological order for pruning.
	snapshotName := fmt.Sprintf("%s.%s.bak", baseName, time.Now().UTC().Format("20060102T150405.000000000"))
	snapshotPath := filepath.Join(historyDir, snapshotName)
	if errWrite := writeFileAtomic(snapshotPath, data, 0o600); errWrite != nil {
		return
	}

	pruneAuthFileHistory(historyDir, baseName)
}

// pruneAuthFileHistory removes snapshots for baseName beyond the retention window,
// keeping the authFileHistoryKeep most recent entries. Errors are ignored.
func pruneAuthFileHistory(historyDir, baseName string) {
	entries, err := os.ReadDir(historyDir)
	if err != nil {
		return
	}
	prefix := baseName + "."
	snapshots := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, prefix) && strings.HasSuffix(name, ".bak") {
			snapshots = append(snapshots, name)
		}
	}
	if len(snapshots) <= authFileHistoryKeep {
		return
	}
	// Names embed a zero-padded timestamp, so ascending lexical order is oldest-first.
	sort.Strings(snapshots)
	for _, name := range snapshots[:len(snapshots)-authFileHistoryKeep] {
		_ = os.Remove(filepath.Join(historyDir, name))
	}
}

// writeFileAtomic writes data to path atomically: it creates a temp file in the
// same directory, writes and fsyncs it, then renames it over the destination.
// A crash or write error therefore never exposes a truncated or empty auth file
// — the previous contents survive intact until the rename completes. The temp
// file is created with perm and cleaned up if the rename does not happen.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	// Best-effort cleanup; after a successful rename tmpName no longer exists and
	// the Remove simply fails silently.
	defer func() { _ = os.Remove(tmpName) }()

	if err = tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err = tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err = tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// List enumerates all auth JSON files under the configured directory.
func (s *FileTokenStore) List(ctx context.Context) ([]*cliproxyauth.Auth, error) {
	dir := s.baseDirSnapshot()
	if dir == "" {
		return nil, fmt.Errorf("auth filestore: directory not configured")
	}
	entries := make([]*cliproxyauth.Auth, 0)
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if path != dir && strings.EqualFold(d.Name(), "incident-archives") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(d.Name()), ".json") {
			return nil
		}
		auths, errReadAuths := s.readAuthFiles(path, dir)
		if errReadAuths != nil {
			return nil
		}
		if len(auths) > 0 {
			entries = append(entries, auths...)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return entries, nil
}

// Delete removes the auth file.
func (s *FileTokenStore) Delete(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("auth filestore: id is empty")
	}
	path, err := s.resolveDeletePath(id)
	if err != nil {
		return err
	}
	if err = os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("auth filestore: delete failed: %w", err)
	}
	return nil
}

func (s *FileTokenStore) resolveDeletePath(id string) (string, error) {
	if strings.ContainsRune(id, os.PathSeparator) || filepath.IsAbs(id) {
		return id, nil
	}
	dir := s.baseDirSnapshot()
	if dir == "" {
		return "", fmt.Errorf("auth filestore: directory not configured")
	}
	return filepath.Join(dir, id), nil
}

func (s *FileTokenStore) readAuthFiles(path, baseDir string) ([]*cliproxyauth.Auth, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read file: %w", err)
	}
	if len(data) == 0 {
		return nil, nil
	}
	metadata := make(map[string]any)
	if err = json.Unmarshal(data, &metadata); err != nil {
		return nil, fmt.Errorf("unmarshal auth json: %w", err)
	}
	cliproxyauth.NormalizeCredentialMetadata(metadata)
	if errWeight := cliproxyauth.ValidateAuthWeight(&cliproxyauth.Auth{Metadata: metadata}); errWeight != nil {
		return nil, errWeight
	}
	provider, _ := metadata["type"].(string)
	provider = strings.TrimSpace(provider)
	if strings.EqualFold(provider, "gemini") {
		return nil, nil
	}
	info, errStat := os.Stat(path)
	if errStat != nil {
		return nil, fmt.Errorf("stat file: %w", errStat)
	}
	if parser := currentPluginAuthParser(); parser != nil {
		auths, handled, errParse := parsePluginAuthFile(parser, pluginapi.AuthParseRequest{
			Provider: provider,
			Path:     path,
			FileName: s.idFor(path, baseDir),
			RawJSON:  data,
		})
		if errParse == nil && handled {
			auths = compactPluginAuths(auths)
			if len(auths) == 0 {
				return nil, nil
			}
			disabled, _ := metadata["disabled"].(bool)
			for index, auth := range auths {
				if auth == nil {
					continue
				}
				cliproxyauth.NormalizeCredentialMetadata(auth.Metadata)
				if len(auths) > 1 {
					cliproxyauth.MarkPluginVirtualAuth(auth, path, index)
				}
				auth.CreatedAt = info.ModTime()
				auth.UpdatedAt = info.ModTime()
				if auth.Attributes == nil {
					auth.Attributes = make(map[string]string)
				}
				auth.Attributes[cliproxyauth.AttributePath] = path
				auth.Attributes[cliproxyauth.AttributeSource] = path
				auth.Attributes[cliproxyauth.AttributeSourceBackend] = cliproxyauth.AuthSourceFile
				if disabled {
					auth.Disabled = true
					auth.Status = cliproxyauth.StatusDisabled
					if auth.Metadata == nil {
						auth.Metadata = make(map[string]any)
					}
					auth.Metadata["disabled"] = true
				}
				if p, ok := metadata["proxy_url"].(string); ok && auth.ProxyURL == "" {
					auth.ProxyURL = strings.TrimSpace(p)
				}
				if pref, ok := metadata["prefix"].(string); ok && auth.Prefix == "" {
					auth.Prefix = strings.Trim(strings.TrimSpace(pref), "/")
				}
				if errWeight := cliproxyauth.ApplyAuthWeightMetadata(auth, metadata); errWeight != nil {
					return nil, errWeight
				}
				cliproxyauth.ApplyAuthPriorityMetadata(auth, metadata)
				if _, inherited := auth.Attributes[cliproxyauth.AttributeFilePriority]; inherited {
					if setter, ok := auth.Storage.(interface{ SetMetadata(map[string]any) }); ok {
						setter.SetMetadata(auth.Metadata)
					}
				}
				cliproxyauth.ApplyCustomHeadersFromMetadata(auth)
			}
			return auths, nil
		}
	}
	if provider == "" {
		provider = "unknown"
	}
	info, errStat = os.Stat(path)
	if errStat != nil {
		return nil, fmt.Errorf("stat file: %w", errStat)
	}
	id := s.idFor(path, baseDir)
	disabled, _ := metadata["disabled"].(bool)
	// autoQuarantined restores the fork's terminal-auth-failure quarantine
	// lock (see markAutoQuarantine/clearAutoQuarantine in
	// sdk/cliproxy/auth/conductor_auto_quarantine.go) from the persisted
	// Metadata key so it survives a process restart. Without this, the lock
	// only ever lived on the in-memory Auth struct and a restart silently
	// re-exposed a terminally revoked credential as a fresh, active one.
	autoQuarantined, _ := metadata["auto_quarantined"].(bool)
	status := cliproxyauth.StatusActive
	switch {
	case disabled:
		// An operator-disabled account keeps StatusDisabled for display even
		// if it was also auto-quarantined before being disabled (operators
		// can disable an already-quarantined credential; see
		// applyAuthDisabledState, which does not clear an existing
		// quarantine on disable). AutoQuarantined is still set below
		// regardless, so the selector's isAuthBlockedForModel OR-check
		// blocks on either reason independently.
		status = cliproxyauth.StatusDisabled
	case autoQuarantined:
		status = cliproxyauth.StatusQuarantined
	}
	// MERGE-DECISION: keep-both — 保 fork quarantine 恢复(AutoQuarantined/Unavailable)+NextRefreshAfter 计算，采上游 Prefix/ProxyURL 字段

	// Calculate NextRefreshAfter from expires_at (20 minutes before expiry)
	var nextRefreshAfter time.Time
	if expiresAtStr, ok := metadata["expires_at"].(string); ok && expiresAtStr != "" {
		if expiresAt, err := time.Parse(time.RFC3339, expiresAtStr); err == nil {
			nextRefreshAfter = expiresAt.Add(-20 * time.Minute)
		}
	}

	proxyURL := ""
	if p, ok := metadata["proxy_url"].(string); ok {
		proxyURL = strings.TrimSpace(p)
	}
	prefix := ""
	if rawPrefix, ok := metadata["prefix"].(string); ok {
		trimmed := strings.TrimSpace(rawPrefix)
		trimmed = strings.Trim(trimmed, "/")
		if trimmed != "" && !strings.Contains(trimmed, "/") {
			prefix = trimmed
		}
	}

	auth := &cliproxyauth.Auth{
		ID:              id,
		Provider:        provider,
		FileName:        id,
		Label:           s.labelFor(metadata),
		Prefix:          prefix,
		ProxyURL:        proxyURL,
		Status:          status,
		Disabled:        disabled,
		AutoQuarantined: autoQuarantined,
		// Unavailable mirrors markAutoQuarantine's own in-memory state so a
		// restored record is byte-for-byte consistent with a live-quarantined
		// one, the same invariant preserveQuarantineFieldsOnStaleWriteback
		// already protects against a stale write-back rolling back.
		Unavailable: autoQuarantined,
		Attributes: map[string]string{
			cliproxyauth.AttributePath:          path,
			cliproxyauth.AttributeSource:        path,
			cliproxyauth.AttributeSourceBackend: cliproxyauth.AuthSourceFile,
		},
		Metadata:         metadata,
		CreatedAt:        info.ModTime(),
		UpdatedAt:        info.ModTime(),
		LastRefreshedAt:  time.Time{},
		NextRefreshAfter: nextRefreshAfter,
	}
	if email, ok := metadata["email"].(string); ok && email != "" {
		auth.Attributes["email"] = email
	}
	if autoQuarantined {
		if reason, ok := metadata["quarantine_reason"].(string); ok {
			auth.QuarantineReason = reason
		}
		if quarantinedAtStr, ok := metadata["quarantined_at"].(string); ok && quarantinedAtStr != "" {
			if quarantinedAt, err := time.Parse(time.RFC3339, quarantinedAtStr); err == nil {
				auth.QuarantinedAt = quarantinedAt
			}
		}
	}
	cliproxyauth.ApplyRuntimeFieldsFromMetadata(auth)
	cliproxyauth.ApplyCustomHeadersFromMetadata(auth)
	// Restore the terminal reauth-required lock (persisted by
	// markRefreshReauthRequiredWithReason) the same way autoQuarantined is
	// restored just above, so a dead refresh token survives a process restart
	// as an abnormal, unroutable record instead of a fresh StatusActive one.
	// It is a no-op when disabled/auto-quarantined already own a stronger
	// terminal Status (see ApplyReauthRequiredStateFromMetadata).
	cliproxyauth.ApplyReauthRequiredStateFromMetadata(auth)
	return []*cliproxyauth.Auth{auth}, nil
}

func (s *FileTokenStore) readAuthFile(path, baseDir string) (*cliproxyauth.Auth, error) {
	auths, errReadAuths := s.readAuthFiles(path, baseDir)
	if errReadAuths != nil || len(auths) == 0 {
		return nil, errReadAuths
	}
	return auths[0], nil
}

func parsePluginAuthFile(parser PluginAuthParser, req pluginapi.AuthParseRequest) ([]*cliproxyauth.Auth, bool, error) {
	if parser == nil {
		return nil, false, nil
	}
	if multiParser, ok := parser.(PluginMultiAuthParser); ok {
		return multiParser.ParseAuths(context.Background(), req)
	}
	auth, handled, errParse := parser.ParseAuth(context.Background(), req)
	if errParse != nil || !handled || auth == nil {
		return nil, handled, errParse
	}
	return []*cliproxyauth.Auth{auth}, true, nil
}

func compactPluginAuths(auths []*cliproxyauth.Auth) []*cliproxyauth.Auth {
	if len(auths) == 0 {
		return nil
	}
	out := auths[:0]
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		if errWeight := cliproxyauth.ValidateAuthWeight(auth); errWeight != nil {
			continue
		}
		out = append(out, auth)
	}
	return out
}

func (s *FileTokenStore) idFor(path, baseDir string) string {
	id := path
	if baseDir != "" {
		if rel, errRel := filepath.Rel(baseDir, path); errRel == nil && rel != "" {
			id = rel
		}
	}
	// On Windows, normalize ID casing to avoid duplicate auth entries caused by case-insensitive paths.
	if runtime.GOOS == "windows" {
		id = strings.ToLower(id)
	}
	return id
}

func (s *FileTokenStore) resolveAuthPath(auth *cliproxyauth.Auth) (string, error) {
	if auth == nil {
		return "", fmt.Errorf("auth filestore: auth is nil")
	}
	if auth.Attributes != nil {
		if p := strings.TrimSpace(auth.Attributes["path"]); p != "" {
			return p, nil
		}
	}
	if fileName := strings.TrimSpace(auth.FileName); fileName != "" {
		if filepath.IsAbs(fileName) {
			return fileName, nil
		}
		if dir := s.baseDirSnapshot(); dir != "" {
			return filepath.Join(dir, fileName), nil
		}
		return fileName, nil
	}
	if auth.ID == "" {
		return "", fmt.Errorf("auth filestore: missing id")
	}
	if filepath.IsAbs(auth.ID) {
		return auth.ID, nil
	}
	dir := s.baseDirSnapshot()
	if dir == "" {
		return "", fmt.Errorf("auth filestore: directory not configured")
	}
	return filepath.Join(dir, auth.ID), nil
}

func (s *FileTokenStore) labelFor(metadata map[string]any) string {
	if metadata == nil {
		return ""
	}
	if v, ok := metadata["label"].(string); ok && v != "" {
		return v
	}
	if v, ok := metadata["email"].(string); ok && v != "" {
		return v
	}
	if project, ok := metadata["project_id"].(string); ok && project != "" {
		return project
	}
	return ""
}

func (s *FileTokenStore) baseDirSnapshot() string {
	s.dirLock.RLock()
	defer s.dirLock.RUnlock()
	return s.baseDir
}

func extractAccessToken(metadata map[string]any) string {
	if at, ok := metadata["access_token"].(string); ok {
		if v := strings.TrimSpace(at); v != "" {
			return v
		}
	}
	if tokenMap, ok := metadata["token"].(map[string]any); ok {
		if at, ok := tokenMap["access_token"].(string); ok {
			if v := strings.TrimSpace(at); v != "" {
				return v
			}
		}
	}
	return ""
}

// jsonEqual compares two JSON blobs by parsing them into Go objects and deep comparing.
func jsonEqual(a, b []byte) bool {
	var objA any
	var objB any
	if err := json.Unmarshal(a, &objA); err != nil {
		return false
	}
	if err := json.Unmarshal(b, &objB); err != nil {
		return false
	}
	return deepEqualJSON(objA, objB)
}

func deepEqualJSON(a, b any) bool {
	switch valA := a.(type) {
	case map[string]any:
		valB, ok := b.(map[string]any)
		if !ok || len(valA) != len(valB) {
			return false
		}
		for key, subA := range valA {
			subB, ok1 := valB[key]
			if !ok1 || !deepEqualJSON(subA, subB) {
				return false
			}
		}
		return true
	case []any:
		sliceB, ok := b.([]any)
		if !ok || len(valA) != len(sliceB) {
			return false
		}
		for i := range valA {
			if !deepEqualJSON(valA[i], sliceB[i]) {
				return false
			}
		}
		return true
	case float64:
		valB, ok := b.(float64)
		if !ok {
			return false
		}
		return valA == valB
	case string:
		valB, ok := b.(string)
		if !ok {
			return false
		}
		return valA == valB
	case bool:
		valB, ok := b.(bool)
		if !ok {
			return false
		}
		return valA == valB
	case nil:
		return b == nil
	default:
		return false
	}
}
