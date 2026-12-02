package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// configSchemaVersion is bumped whenever the on-disk Config shape changes
// in a non-additive way. Migrations live in migrateConfig().
//
// v2 adds Project.Kind + the cloud-connection fields (CloudURL, …). The
// migration is purely additive — existing entries are stamped Kind="local".
const configSchemaVersion = 2

// recentProjectsCap bounds the MRU list — beyond this we drop the oldest.
const recentProjectsCap = 20

// ChannelStable / ChannelPrerelease are the two release channels the
// updater understands.
const (
	ChannelStable     = "stable"
	ChannelPrerelease = "prerelease"
)

// Config is the on-disk shape of the desktop app's user preferences.
// Stored at <UserConfigDir>/Iterion/config.json. Atomic writes via
// tempfile + rename. All public Read/Write APIs are mutex-guarded.
type Config struct {
	Version          int            `json:"version"`
	RecentProjects   []Project      `json:"recent_projects"`
	CurrentProjectID string         `json:"current_project_id"`
	Window           WindowState    `json:"window"`
	Updater          UpdaterPrefs   `json:"updater"`
	Telemetry        TelemetryPrefs `json:"telemetry"`
	FirstRunDone     bool           `json:"first_run_done"`

	// path is the resolved on-disk location. Not serialised.
	path string `json:"-"`
	// mu guards every mutation + the in-memory copy that's about to be
	// serialised. Acquired by Save().
	mu sync.Mutex `json:"-"`
	// now is the wall clock behind LastOpened; nil means time.Now. A test
	// sets a clock that does not move between touches, as Windows' does
	// within its granularity. Not serialised.
	now func() time.Time `json:"-"`
}

// ProjectKindLocal / ProjectKindCloud discriminate a MRU entry. An empty
// Kind is treated as local (back-compat with v1 configs).
const (
	ProjectKindLocal = "local"
	ProjectKindCloud = "cloud"
)

// Project is a registered connection the user has interacted with — either
// a LOCAL iterion project (a directory + optional store, served by the
// embedded server / per-project daemon) or a CLOUD connection (a remote
// iterion instance reached over the authenticating loopback proxy). Both
// kinds share the one MRU list and the CurrentProjectID selector so the
// switcher, sort/cap logic, and every binding stay uniform.
type Project struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Kind       string    `json:"kind,omitempty"` // "local" (default/empty) | "cloud"
	Dir        string    `json:"dir"`
	StoreDir   string    `json:"store_dir,omitempty"`
	BotsPaths  []string  `json:"bots_paths,omitempty"`
	EnvFile    string    `json:"env_file,omitempty"`
	LastOpened time.Time `json:"last_opened"`
	Color      string    `json:"color,omitempty"`

	// Cloud-connection fields (Kind == "cloud" only; empty for local).
	// The refresh token is NEVER stored here — it lives in the OS keychain
	// under "cloud_refresh:<ID>" (see keychain.go / cloud.go).
	CloudURL     string `json:"cloud_url,omitempty"`      // remote base, e.g. https://cloud.iterion.io
	CloudUserID  string `json:"cloud_user_id,omitempty"`  // identity + keychain namespacing
	CloudEmail   string `json:"cloud_email,omitempty"`    // display in the switcher
	ActiveOrgID  string `json:"active_org_id,omitempty"`  // last-selected org (cache)
	ActiveTeamID string `json:"active_team_id,omitempty"` // last-selected team (cache)
}

// IsCloud reports whether this entry is a remote cloud connection.
func (p *Project) IsCloud() bool { return p.Kind == ProjectKindCloud }

// WindowState is the persisted geometry restored on next startup.
type WindowState struct {
	Width      int  `json:"width"`
	Height     int  `json:"height"`
	X          int  `json:"x"`
	Y          int  `json:"y"`
	Maximised  bool `json:"maximised"`
	Fullscreen bool `json:"fullscreen"`
}

// UpdaterPrefs controls auto-update behaviour.
type UpdaterPrefs struct {
	Channel       string    `json:"channel"`    // stable / prerelease
	AutoCheck     bool      `json:"auto_check"` // default true
	LastCheckedAt time.Time `json:"last_checked_at"`
	LastAppliedAt time.Time `json:"last_applied_at"`
	LastSeenVer   string    `json:"last_seen_version"`
}

// TelemetryPrefs is reserved for v2; default disabled.
type TelemetryPrefs struct {
	Enabled bool `json:"enabled"`
}

// NewConfig returns a Config with v1 defaults. Callers wanting persistence
// should prefer LoadConfig.
func NewConfig() *Config {
	return &Config{
		Version: configSchemaVersion,
		Window:  WindowState{Width: 1400, Height: 900},
		Updater: UpdaterPrefs{Channel: ChannelStable, AutoCheck: true},
	}
}

// configPath returns the canonical on-disk location.
func configPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("user config dir: %w", err)
	}
	d := filepath.Join(dir, "Iterion")
	if err := os.MkdirAll(d, 0o755); err != nil {
		return "", fmt.Errorf("mkdir %q: %w", d, err)
	}
	return filepath.Join(d, "config.json"), nil
}

// LoadConfig reads (or initialises) the config file. Missing file → fresh
// Config; corrupt JSON → return an error so the caller can decide whether
// to overwrite (the desktop App falls back to NewConfig() and logs).
func LoadConfig() (*Config, error) {
	path, err := configPath()
	if err != nil {
		return nil, err
	}
	return loadConfigFrom(path)
}

func loadConfigFrom(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			c := NewConfig()
			c.path = path
			return c, nil
		}
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	c.path = path
	migrateConfig(&c)
	return &c, nil
}

// migrateConfig brings older on-disk shapes up to the current
// configSchemaVersion. Each step is idempotent; new versions append a new
// case. v0 (zero-value Version field) is treated as "fresh from an older
// build that didn't write the field".
func migrateConfig(c *Config) {
	if c.Version == 0 {
		// v0 → v1: ensure default Window + Updater are populated when
		// loading a config written by a build that didn't have them.
		if c.Window.Width == 0 || c.Window.Height == 0 {
			c.Window.Width = 1400
			c.Window.Height = 900
		}
		if c.Updater.Channel == "" {
			c.Updater.Channel = ChannelStable
			c.Updater.AutoCheck = true
		}
		c.Version = 1
	}
	if c.Version == 1 {
		// v1 → v2: Project gained Kind + cloud fields. Stamp every existing
		// entry as local (v1 only ever held local projects). Idempotent.
		for i := range c.RecentProjects {
			if c.RecentProjects[i].Kind == "" {
				c.RecentProjects[i].Kind = ProjectKindLocal
			}
		}
		c.Version = 2
	}
}

// Save serialises and atomically writes the config. Tempfile + rename so
// a crash mid-write can never leave a half-written file.
func (c *Config) Save() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.saveLocked()
}

func (c *Config) saveLocked() error {
	if c.path == "" {
		path, err := configPath()
		if err != nil {
			return err
		}
		c.path = path
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(c.path)
	tmp, err := os.CreateTemp(dir, "config.json.tmp.*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, c.path)
}

// CurrentProject returns a pointer to the project matching CurrentProjectID,
// or nil if none. Pointer is into the slice; do not mutate without holding mu.
func (c *Config) CurrentProject() *Project {
	if c.CurrentProjectID == "" {
		return nil
	}
	for i := range c.RecentProjects {
		if c.RecentProjects[i].ID == c.CurrentProjectID {
			return &c.RecentProjects[i]
		}
	}
	return nil
}

// AddProject inserts (or refreshes) the project with the given absolute
// directory and returns its canonical struct. Updates LastOpened, MRU
// ordering, and CurrentProjectID. Caller is responsible for Save().
func (c *Config) AddProject(absDir string) Project {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Look up by Dir — if already registered, refresh.
	for i := range c.RecentProjects {
		if c.RecentProjects[i].Dir == absDir {
			c.RecentProjects[i].LastOpened = c.openedNowLocked()
			c.CurrentProjectID = c.RecentProjects[i].ID
			c.sortByMRU()
			return c.RecentProjects[i]
		}
	}
	p := Project{
		ID:         randomID(),
		Name:       filepath.Base(absDir),
		Kind:       ProjectKindLocal,
		Dir:        absDir,
		LastOpened: c.openedNowLocked(),
	}
	c.RecentProjects = append(c.RecentProjects, p)
	c.CurrentProjectID = p.ID
	c.sortByMRU()
	c.capRecents()
	return p
}

// AddCloudConnection inserts (or refreshes) a remote cloud connection keyed
// on (cloudURL, userID) — the same identity can be registered once per
// remote. Mirrors AddProject's MRU/current/refresh semantics but carries no
// Dir/StoreDir. Caller is responsible for Save(). The refresh token is not
// touched here; it is persisted to the keychain by the login path.
func (c *Config) AddCloudConnection(cloudURL, userID, email, name string) Project {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.RecentProjects {
		p := &c.RecentProjects[i]
		if p.IsCloud() && p.CloudURL == cloudURL && p.CloudUserID == userID {
			p.LastOpened = c.openedNowLocked()
			p.CloudEmail = email
			if name != "" {
				p.Name = name
			}
			c.CurrentProjectID = p.ID
			c.sortByMRU()
			return *p
		}
	}
	if name == "" {
		name = cloudDisplayName(cloudURL)
	}
	p := Project{
		ID:          randomID(),
		Name:        name,
		Kind:        ProjectKindCloud,
		CloudURL:    cloudURL,
		CloudUserID: userID,
		CloudEmail:  email,
		LastOpened:  c.openedNowLocked(),
	}
	c.RecentProjects = append(c.RecentProjects, p)
	c.CurrentProjectID = p.ID
	c.sortByMRU()
	c.capRecents()
	return p
}

// cloudDisplayName derives a switcher label from a cloud base URL (host,
// stripped of a leading "www."), falling back to the raw string.
func cloudDisplayName(cloudURL string) string {
	u, err := url.Parse(cloudURL)
	if err != nil || u.Host == "" {
		return cloudURL
	}
	return strings.TrimPrefix(u.Host, "www.")
}

// ProjectByID returns a copy of the project entry with the given id, or
// nil when there's no match. The copy is intentional — callers shouldn't
// hold a pointer into the slice after a subsequent mutation rebuckets it.
func (c *Config) ProjectByID(id string) *Project {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.RecentProjects {
		if c.RecentProjects[i].ID == id {
			p := c.RecentProjects[i]
			return &p
		}
	}
	return nil
}

// RemoveProject drops the project with the given ID. Returns true if it
// was present. If the removed project was current, CurrentProjectID is
// cleared and the new MRU head (if any) becomes current.
func (c *Config) RemoveProject(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	idx := -1
	for i := range c.RecentProjects {
		if c.RecentProjects[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false
	}
	c.RecentProjects = append(c.RecentProjects[:idx], c.RecentProjects[idx+1:]...)
	if c.CurrentProjectID == id {
		c.CurrentProjectID = ""
		if len(c.RecentProjects) > 0 {
			c.CurrentProjectID = c.RecentProjects[0].ID
		}
	}
	return true
}

// SetCurrentProject flips CurrentProjectID. Returns true on success, false
// if the id is not in RecentProjects.
func (c *Config) SetCurrentProject(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.RecentProjects {
		if c.RecentProjects[i].ID == id {
			c.RecentProjects[i].LastOpened = c.openedNowLocked()
			c.CurrentProjectID = id
			c.sortByMRU()
			return true
		}
	}
	return false
}

// openedNowLocked is the LastOpened stamp for the project being touched:
// now, or just after the newest stamp in the list when the clock has not
// moved past it. The MRU order is a sort on these stamps, and on Windows
// two touches within the system clock's granularity (milliseconds) read
// the same time, so the stable sort kept the older project first.
// The floor is a UTC instant: a loaded stamp keeps its offset, and one
// nanosecond past 9999-12-31T23:59:59.999999999+14:00 is year 10000 in that
// offset. A stamp at latestStamp is no floor: the next instant is year 10000
// even in UTC, which time.Time cannot marshal to JSON, so following it would
// make every Save fail. Such stamps only come from a hand-edited or corrupt
// config.
func (c *Config) openedNowLocked() time.Time {
	clock := c.now
	if clock == nil {
		clock = time.Now
	}
	now := clock().UTC()
	for _, p := range c.RecentProjects {
		if !now.After(p.LastOpened) && p.LastOpened.Before(latestStamp) {
			now = p.LastOpened.UTC().Add(time.Nanosecond)
		}
	}
	return now
}

// latestStamp is the last UTC instant time.Time marshals to JSON (RFC 3339
// allows four-digit years only).
var latestStamp = time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.UTC)

func (c *Config) sortByMRU() {
	sort.SliceStable(c.RecentProjects, func(i, j int) bool {
		return c.RecentProjects[i].LastOpened.After(c.RecentProjects[j].LastOpened)
	})
}

func (c *Config) capRecents() {
	if len(c.RecentProjects) > recentProjectsCap {
		c.RecentProjects = c.RecentProjects[:recentProjectsCap]
	}
}

func randomID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand failure: fall back to a timestamp-based ID. Not
		// cryptographically random but unique-enough for an MRU key.
		return fmt.Sprintf("p-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
