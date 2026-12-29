package ccbridge

import (
	"os"
	"strings"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

// Apply the same prefix and effort normalization to the dispatch guard
// and the management collision check, including names containing slashes.
func matchesName(model string, match func(string) bool) bool {
	name, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(model)), "(")
	for name != "" {
		// Bound the work spent hashing suffixes of very long prefixed IDs.
		if len(name) <= 160 && match(name) {
			return true
		}
		_, rest, ok := strings.Cut(name, "/")
		if !ok {
			break
		}
		name = rest
	}
	return false
}

func sharedModel(name string) bool {
	for _, id := range registry.GetGlobalRegistry().RegisteredModelIDs() {
		if matchesName(id, func(part string) bool { return strings.EqualFold(part, name) }) {
			return true
		}
	}
	return false
}

// Keep only name digests between requests. A restored config may introduce
// active names absent from a nonempty sidecar, so always union both sources.
type nameSnapshot struct {
	path             string
	current, history os.FileInfo
	names            map[string]bool
	historyInvalid   bool
}

var snapshot struct {
	sync.Mutex
	nameSnapshot
}

func sameVersion(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b) && a.ModTime().Equal(b.ModTime()) && a.Size() == b.Size() && a.Mode() == b.Mode()
}

func reservedNames(path string) nameSnapshot {
	snapshot.Lock()
	defer snapshot.Unlock()
	current, currentErr := os.Lstat(path)
	history, historyErr := os.Lstat(path + ".reserved")
	cacheable := (currentErr == nil || os.IsNotExist(currentErr)) && (historyErr == nil || os.IsNotExist(historyErr))
	if cacheable && path == snapshot.path && sameVersion(current, snapshot.current) && sameVersion(history, snapshot.history) {
		return snapshot.nameSnapshot
	}
	names, err := readReservations(path + ".reserved")
	if names == nil {
		names = make(map[string]bool)
	}
	if cfg, loadErr := loadRoutes(path); loadErr == nil {
		for _, v := range cfg.Routes {
			names[nameDigest(v.Alias)] = true
			names[nameDigest(v.Upstream)] = true
		}
	} else if current != nil {
		cacheable = false
	}
	result := nameSnapshot{path, current, history, names, err != nil}
	if cacheable && err == nil {
		snapshot.nameSnapshot = result
	}
	return result
}

// Reserved is checked before logging and dispatch. If history is damaged,
// continue serving unrelated public models while withholding unknown names.
func Reserved(model string) bool {
	if model == "" {
		return false
	}
	snap := reservedNames(configPath())
	if matchesName(model, func(name string) bool {
		return name == Alias || name == upstream || snap.names[nameDigest(name)]
	}) {
		return true
	}
	if snap.historyInvalid {
		name, _, _ := strings.Cut(strings.TrimSpace(model), "(")
		return len(registry.GetGlobalRegistry().GetModelProviders(name)) == 0
	}
	return false
}
