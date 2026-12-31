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
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"golang.org/x/crypto/nacl/box"
)

const (
	legacyID     = "legacy"
	maxFileBytes = 256 << 10
	maxRoutes    = 64
)

var (
	routeID     = regexp.MustCompile(`^[0-9a-f]{32}$`)
	routeAlias  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
	routeModel  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]{0,159}$`)
	genericKey  = regexp.MustCompile(`^[!-~]{8,512}$`)
	errConflict = errors.New("model_conflict")
	errBackup   = errors.New("backup_conflict")
	errKey      = errors.New("invalid_key_box")
)

// Public fields are separated from the credentials in storage. All routes
// inherit the single, operator-provisioned caller scope.
type routeFields struct {
	ImageMode     string  `json:"image_mode,omitempty"`
	BackupRouteID *string `json:"backup_route_id,omitempty"`
	UseBackup     bool    `json:"use_backup,omitempty"`
	VisionSource  string  `json:"vision_source,omitempty"`
	VisionMode    string  `json:"vision_mode,omitempty"`
	VisionBaseURL string  `json:"vision_base_url,omitempty"`
	// Accepted for older clients that round-trip a view, never trusted or stored.
	VisionKeySet *bool `json:"vision_key_set,omitempty"`
	// Only applies to this route's managed OpenAI-compatible image requests.
	VisionDirect *bool  `json:"vision_direct,omitempty"`
	Mode         string `json:"compaction_mode,omitempty"`
	RecentTokens *int   `json:"recent_history_tokens,omitempty"`
	Settings
	Provider string `json:"provider_name"`
	BaseURL  string `json:"base_url"`
}
type routeView struct {
	ID string `json:"id"`
	routeFields
}
type routeRecord struct {
	VisionKey    string `json:"vision_api_key,omitempty"`
	VisionTarget string `json:"vision_channel_target,omitempty"`
	routeView
	Key string `json:"api_key"`
}
type routeFile struct {
	Version    int           `json:"version"`
	Scope      string        `json:"caller_scope"`
	Routes     []routeRecord `json:"routes"`
	Generation string        `json:"generation"`
	Revision   string        `json:"-"`
}
type routeChange struct {
	VisionKeyBox string       `json:"vision_key_box"`
	Revision     string       `json:"revision"`
	Action       string       `json:"action"`
	ID           string       `json:"id"`
	Fields       *routeFields `json:"settings"`
	KeyBox       string       `json:"key_box"`
}

func (s routeFields) valid() bool {
	switch s.ImageMode {
	case "", "auto", "separate", "off":
	case "native":
		if !nativeTarget(s.BaseURL, s.Upstream) || s.UseBackup {
			return false
		}
	default:
		return false
	}
	if s.RecentTokens != nil && *s.RecentTokens != 0 && *s.RecentTokens != 80000 && *s.RecentTokens != 120000 {
		return false
	}
	switch s.Mode {
	case "", standardMode, structuredMode, recentMode:
	default:
		return false
	}

	return routeAlias.MatchString(s.Alias) && !strings.EqualFold(s.Alias, "auto") &&
		routeModel.MatchString(s.Upstream) && !strings.EqualFold(s.Upstream, "auto") &&
		!strings.EqualFold(s.Alias, s.Upstream) && validBaseURL(s.BaseURL) &&
		s.validVision() &&
		strings.TrimSpace(s.Provider) != "" && utf8.RuneCountInString(s.Provider) <= 64 &&
		strings.TrimSpace(s.DisplayName) != "" && utf8.RuneCountInString(s.DisplayName) <= 80 &&
		utf8.RuneCountInString(s.Description) <= 240 &&
		strings.IndexFunc(s.Provider+s.DisplayName+s.Description, unicode.IsControl) < 0
}

func (f routeFile) valid() bool {
	if len(f.Routes) == 0 || len(f.Routes) > maxRoutes || len(f.Scope) != 64 || f.Routes[0].ID != legacyID {
		return false
	}
	ids := make(map[string]bool)
	aliases := make(map[string]bool)
	for _, r := range f.Routes {
		alias := strings.ToLower(r.Alias)
		if ((r.Mode != "" || r.RecentTokens != nil) && !supportsHandoff(r.ID, r.BaseURL, r.Upstream)) || !r.valid() || !r.validVisionSecrets() || (r.ID != legacyID && !routeID.MatchString(r.ID)) || ids[r.ID] || aliases[alias] ||
			(r.ID != legacyID && alias == Alias) || alias == upstream || !genericKey.MatchString(r.Key) {
			return false
		}
		ids[r.ID] = true
		aliases[alias] = true
	}
	aliases[Alias] = true
	for _, r := range f.Routes {
		if aliases[strings.ToLower(r.Upstream)] {
			return false
		}
	}
	return f.validBackups()
}

// Reading an old CC file never changes it. Only a successful mutation
// migrates to v2. A v1 server cannot mistake a custom key for the CC key.
func loadRoutes(path string) (routeFile, error) {
	var f routeFile
	data, err := readFile(path)
	if err != nil || json.Unmarshal(data, &f) != nil {
		return routeFile{}, errSettings
	}
	if f.Version == 0 && f.Routes == nil {
		old, err := legacyConfig(data)
		if err != nil {
			return routeFile{}, err
		}
		f.Scope = old.Scope
		f.Routes = []routeRecord{{routeView: routeView{ID: legacyID, routeFields: routeFields{Settings: old.Settings, Provider: "Compute Cheap", BaseURL: defaultURL}}, Key: old.Key}}
	} else if f.Version != 2 || !f.valid() {
		return routeFile{}, errSettings
	}
	sum := sha256.Sum256(data)
	f.Revision = hex.EncodeToString(sum[:])
	return f, nil
}

func (f *routeFile) save(path string, previous []Settings) error {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	f.Generation = hex.EncodeToString(nonce[:])
	f.Version = 2
	data, err := json.Marshal(f)
	if err != nil || len(data) > maxFileBytes {
		return errSettings
	}
	for _, r := range f.Routes {
		previous = append(previous, r.Settings)
	}
	if err = storeReservations(path, previous...); err != nil {
		return err
	}
	if err = atomicWrite(path, data, f.Revision); err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	f.Revision = hex.EncodeToString(sum[:])
	return nil
}

func (r *Route) applyChange(f *routeFile, p routeChange) error {
	idx := -1
	var previous []Settings
	for i, item := range f.Routes {
		if item.ID == p.ID {
			idx = i
		}
		previous = append(previous, item.Settings)
	}
	var item routeRecord
	switch p.Action {
	case "delete":
		if idx <= 0 || p.Fields != nil || p.KeyBox != "" || p.VisionKeyBox != "" {
			return errSettings
		}
		f.Routes = append(f.Routes[:idx], f.Routes[idx+1:]...)
		if !f.validBackups() {
			return errBackup
		}
		return f.save(r.path, previous)
	case "create":
		if p.ID != "" || len(f.Routes) >= maxRoutes {
			return errSettings
		}
		var id [16]byte
		if _, err := rand.Read(id[:]); err != nil {
			return err
		}
		item.ID = hex.EncodeToString(id[:])
	case "update":
		if idx < 0 {
			return errSettings
		}
		item = f.Routes[idx]
	default:
		return errSettings
	}
	if err := r.prepareVision(f, &item, p); err != nil {
		return err
	}
	if p.Fields.ImageMode == "" && p.Action == "update" {
		p.Fields.ImageMode = item.ImageMode
	}
	if !p.Fields.valid() {
		return errSettings
	}
	fields := *p.Fields
	if fields.BackupRouteID == nil {
		if fields.UseBackup {
			return errSettings
		}
		fields.BackupRouteID, fields.UseBackup = item.BackupRouteID, item.UseBackup
	}
	if f.activeBackup(item.ID) && (fields.BaseURL != item.BaseURL || fields.Upstream != item.Upstream || p.KeyBox != "") {
		return errBackup
	}
	if !supportsHandoff(item.ID, fields.BaseURL, fields.Upstream) {
		if fields.Mode != "" || fields.RecentTokens != nil {
			return errSettings
		}
	} else if fields.Mode == "" {
		// Preserve a previously selected mode when older clients omit it.
		fields.Mode = item.Mode
	}
	if fields.RecentTokens == nil && supportsHandoff(item.ID, fields.BaseURL, fields.Upstream) {
		fields.RecentTokens = item.RecentTokens
	}
	fields.Provider = strings.TrimSpace(fields.Provider)
	fields.DisplayName = strings.TrimSpace(fields.DisplayName)
	fields.Description = strings.TrimSpace(fields.Description)
	if !strings.EqualFold(fields.Alias, item.Alias) {
		names, err := readReservations(r.path + ".reserved")
		if err != nil {
			return err
		}
		if (names[nameDigest(fields.Alias)] && !(item.ID == legacyID && fields.Alias == Alias)) || sharedModel(fields.Alias) {
			return errConflict
		}
	}
	if fields.Upstream != item.Upstream && sharedModel(fields.Upstream) {
		return errConflict
	}
	if p.KeyBox != "" {
		// Bind the replacement to both the operation and the exact target URL.
		label := strings.Join([]string{p.Revision, p.Action, p.ID, fields.BaseURL}, "\n")
		key, ok := r.lock.unwrap(p.KeyBox, label)
		if !ok {
			return errKey
		}
		item.Key = key
	} else if fields.BaseURL != item.BaseURL {
		return errKey
	}
	public := fields.visionPublic() + "\n" + fields.Alias + "\n" + fields.Provider + "\n" + fields.DisplayName + "\n" + fields.Description + "\n" + fields.Upstream + "\n" + fields.BaseURL
	if item.VisionKey != "" && (item.VisionKey == item.Key || strings.Contains(public, item.VisionKey)) {
		return errKey
	}
	if strings.Contains(public, f.Scope) || strings.Contains(public, item.Key) || strings.Contains(strings.ToLower(public), "cck_") {
		return errSettings
	}
	for _, existing := range f.Routes {
		if existing.VisionKey != "" && (existing.VisionKey == item.Key || strings.Contains(public, existing.VisionKey)) {
			return errKey
		}
		if strings.Contains(public, existing.Key) {
			return errSettings
		}
		if existing.BaseURL != fields.BaseURL && item.Key == existing.Key {
			return errKey
		}
	}
	item.routeFields = fields
	if idx < 0 {
		f.Routes = append(f.Routes, item)
	} else {
		f.Routes[idx] = item
	}
	if !f.validBackups() {
		return errBackup
	}
	if !f.valid() {
		return errConflict
	}
	return f.save(r.path, previous)
}

// ManageRoutes is mounted only on the authenticated management group.
func (r *Route) ManageRoutes(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if r == nil || r.manager == nil || r.manager.HomeEnabled() {
		c.Status(404)
		return
	}
	if c.Request.URL.RawQuery != "" {
		c.Status(400)
		return
	}
	patch := c.Request.Method == http.MethodPatch
	var change routeChange
	if patch {
		if c.ContentType() != "application/json" {
			c.Status(415)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 8193))
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err != nil || len(raw) > 8192 || !json.Valid(raw) || dec.Decode(&change) != nil {
			c.Status(400)
			return
		}
	}
	if patch && change.Action == "test_text" {
		r.testText(c, change)
		return
	}
	if patch && change.Action == "test_vision" {
		r.testVision(c, change)
		return
	}
	r.lock.Lock()
	defer r.lock.Unlock()
	f, err := loadRoutes(r.path)
	if err != nil {
		if patch {
			c.Status(409)
		} else {
			c.JSON(200, gin.H{"configured": false})
		}
		return
	}
	if r.lock.secret == nil {
		r.lock.public, r.lock.secret, err = box.GenerateKey(rand.Reader)
		if err != nil {
			c.Status(500)
			return
		}
	}
	if patch {
		if change.Revision != f.Revision {
			c.Status(409)
			return
		}
		if err = r.applyChange(&f, change); err != nil {
			switch err {
			case errSettings:
				c.Status(400)
			case errKey:
				c.JSON(400, gin.H{"error": "invalid_key_box"})
			case errConflict, errBackup:
				c.JSON(422, gin.H{"error": err.Error()})
			default:
				c.Status(500)
			}
			return
		}
	}
	views := make([]routeView, 0, len(f.Routes))
	for _, item := range f.Routes {
		view := item.routeView
		view.visionDefaults()
		view.ImageMode = item.imageMode()
		view.VisionKeySet = new(item.VisionKey != "")
		if supportsHandoff(item.ID, item.BaseURL, item.Upstream) && view.Mode == "" {
			view.Mode = standardMode
		}
		views = append(views, view)
	}
	c.JSON(200, gin.H{"configured": true, "routes": views, "text_probe": true, "native_targets": []gin.H{{"base_url": unlidURL, "upstream_model": unlidModel}}, "vision_models": registry.PrivateVisionModels(), "vision_sources": r.visionSources(), "timings": r.recentTimings(f), "revision": f.Revision, "key_public": base64.StdEncoding.EncodeToString(r.lock.public[:])})
}
