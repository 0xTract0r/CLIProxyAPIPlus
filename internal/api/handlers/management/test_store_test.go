package management

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// memoryAuthStore is a lightweight coreauth.Store test double. It keeps records
// in an in-memory map for List/Delete and, mirroring the production file store,
// also persists each saved record's metadata as a JSON credential file once the
// handler wires in a base directory through SetBaseDir (see
// tokenStoreWithBaseDir). saveTokenRecord's trailing
// registerAuthFromFileWithID(ctx, savedPath, nil, ...) reads the saved path back
// from disk with os.ReadFile, exactly as it does against the real store, so the
// fixture must return a readable absolute path rather than a bare basename.
//
// When SetBaseDir has never been called (direct Save calls that only stage a
// record for List, e.g. the Load/Remove concurrency tests), it stays in-memory
// only and returns the record ID, preserving the original stub behavior so those
// tests do not gain surprise disk I/O.
type memoryAuthStore struct {
	mu         sync.Mutex
	items      map[string]*coreauth.Auth
	baseDir    string
	baseDirSet bool
	// fallbackDir backs the rare handler-driven case where the configured
	// AuthDir is empty (e.g. a config.yaml without auth-dir). It is created
	// lazily so a readable absolute path can still be returned.
	fallbackDir string
}

func (s *memoryAuthStore) List(_ context.Context) ([]*coreauth.Auth, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]*coreauth.Auth, 0, len(s.items))
	for _, item := range s.items {
		out = append(out, item)
	}
	return out, nil
}

func (s *memoryAuthStore) Save(ctx context.Context, auth *coreauth.Auth) (string, error) {
	if auth == nil {
		return "", nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.items == nil {
		s.items = make(map[string]*coreauth.Auth)
	}
	s.items[auth.ID] = auth

	// Pure in-memory stub when no handler base dir is in play, or when there is
	// no usable record ID to name a file: return the bare ID like the original.
	if !s.baseDirSet || auth.ID == "" {
		return auth.ID, nil
	}

	dir := s.baseDir
	if dir == "" {
		if s.fallbackDir == "" {
			tmp, err := os.MkdirTemp("", "memory-auth-store-")
			if err != nil {
				return "", err
			}
			s.fallbackDir = tmp
		}
		dir = s.fallbackDir
	}
	path := filepath.Join(dir, auth.ID)

	// Mirror the production file store (see internal/store/objectstore.go): a
	// runtime update of a disabled credential whose file was deliberately
	// removed must not recreate it. saveTokenRecord persists its own record with
	// creation intent, but the follow-up Update(disabled) after an orphan rename
	// does not, so this keeps the just-removed orphan file from being
	// resurrected.
	if auth.Disabled && !coreauth.HasAuthCreationIntent(ctx) {
		if _, statErr := os.Stat(path); errors.Is(statErr, fs.ErrNotExist) {
			return "", nil
		}
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	metadata := auth.Metadata
	if metadata == nil {
		metadata = map[string]any{}
	}
	raw, err := json.Marshal(metadata)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

func (s *memoryAuthStore) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.items, id)
	return nil
}

func (s *memoryAuthStore) SetBaseDir(dir string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.baseDir = dir
	s.baseDirSet = true
}
