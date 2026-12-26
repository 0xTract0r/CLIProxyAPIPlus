package ccbridge

import (
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	"github.com/tidwall/gjson"
)

// The operator explicitly switches subsequent text requests. Never switch in a running stream.
// Keep the original alias, scope, vision policy and compaction envelope bound to the caller.
type textTarget struct {
	base, key, model string
}

func (b *Bridge) textTarget() textTarget {
	if b.backup != nil {
		return *b.backup
	}
	return textTarget{base: b.baseURL(), key: b.key, model: b.upstreamModel()}
}

func (f routeFile) backupFor(item routeRecord) *routeRecord {
	if item.BackupRouteID == nil || *item.BackupRouteID == "" {
		return nil
	}
	for i := range f.Routes {
		route := &f.Routes[i]
		if route.ID == *item.BackupRouteID {
			return route
		}
	}
	return nil
}

func (f routeFile) validBackups() bool {
	for _, route := range f.Routes {
		if route.BackupRouteID == nil || *route.BackupRouteID == "" {
			if route.UseBackup {
				return false
			}
			continue
		}
		to := f.backupFor(route)
		if to == nil || to.Disabled || to.ID == route.ID || (to.BackupRouteID != nil && *to.BackupRouteID != "") {
			return false
		}
	}
	return true
}

// A confirmed destination must not drift when editing a different row.
func (f routeFile) activeBackup(id string) bool {
	for _, route := range f.Routes {
		if route.UseBackup && route.BackupRouteID != nil && *route.BackupRouteID == id {
			return true
		}
	}
	return false
}

const compatibleContext = 128000

func textWindow(base string) int {
	if base == defaultURL {
		return contextSize
	}
	return compatibleContext
}

// 备用入口按目录标称窗口做保守预检，工具、图片转述和还原后的历史均计入。
func (b *Bridge) checkBackupBody(body []byte) error {
	if b.backup == nil {
		return nil
	}
	if err := validateChatFor(body, b.desktop1214()); err != nil {
		return err
	}
	if !b.desktop1214() && hasImageData(string(body)) {
		return errPicture
	}
	window := textWindow(b.backup.base)
	reserve := max(int64(8192), gjson.GetBytes(body, "max_tokens").Int(), gjson.GetBytes(body, "max_completion_tokens").Int())
	if reserve >= int64(window) {
		return errLimit
	}
	budget := window - int(reserve)
	if len(body) <= budget {
		return nil
	}
	tokenizer, err := helps.GetTokenizer(b.backup.model)
	if err != nil {
		return errLimit
	}
	count, err := tokenizer.Count(string(body))
	if err != nil || count > budget {
		return errLimit
	}
	return nil
}
