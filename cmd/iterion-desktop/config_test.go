package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestLoadConfig_Missing_ReturnsDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	c, err := loadConfigFrom(path)
	if err != nil {
		t.Fatalf("loadConfigFrom: %v", err)
	}
	if c.Version != configSchemaVersion {
		t.Errorf("Version = %d, want %d", c.Version, configSchemaVersion)
	}
	if c.Window.Width <= 0 || c.Window.Height <= 0 {
		t.Errorf("default window size missing: %+v", c.Window)
	}
	if c.Updater.Channel != ChannelStable {
		t.Errorf("default channel = %q, want %q", c.Updater.Channel, ChannelStable)
	}
	if !c.Updater.AutoCheck {
		t.Error("default AutoCheck should be true")
	}
}

func TestSaveLoad_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	c := NewConfig()
	c.path = path
	c.AddProject(filepath.Join(dir, "project-a"))
	c.AddProject(filepath.Join(dir, "project-b"))
	if err := c.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	got, err := loadConfigFrom(path)
	if err != nil {
		t.Fatalf("loadConfigFrom: %v", err)
	}
	if len(got.RecentProjects) != 2 {
		t.Fatalf("RecentProjects len = %d, want 2", len(got.RecentProjects))
	}
	// MRU order: project-b (added last) is first.
	if filepath.Base(got.RecentProjects[0].Dir) != "project-b" {
		t.Errorf("MRU head = %q, want project-b", got.RecentProjects[0].Dir)
	}
	if got.CurrentProjectID != got.RecentProjects[0].ID {
		t.Errorf("CurrentProjectID = %q, want MRU head %q",
			got.CurrentProjectID, got.RecentProjects[0].ID)
	}
}

func TestAddProject_DuplicateRefreshes(t *testing.T) {
	c := NewConfig()
	dir := "/tmp/foo"
	p1 := c.AddProject(dir)
	p2 := c.AddProject(dir)
	if p1.ID != p2.ID {
		t.Errorf("expected stable ID across re-add, got %q vs %q", p1.ID, p2.ID)
	}
	if len(c.RecentProjects) != 1 {
		t.Errorf("expected single entry, got %d", len(c.RecentProjects))
	}
}

func TestRemoveProject_PromotesNewCurrent(t *testing.T) {
	c := NewConfig()
	a := c.AddProject("/tmp/a")
	b := c.AddProject("/tmp/b")
	if c.CurrentProjectID != b.ID {
		t.Fatalf("setup: current should be b, got %q", c.CurrentProjectID)
	}
	if !c.RemoveProject(b.ID) {
		t.Fatal("RemoveProject returned false")
	}
	if c.CurrentProjectID != a.ID {
		t.Errorf("CurrentProjectID after remove = %q, want %q", c.CurrentProjectID, a.ID)
	}
}

func TestProjectByID(t *testing.T) {
	c := NewConfig()
	a := c.AddProject("/tmp/a")
	b := c.AddProject("/tmp/b")
	got := c.ProjectByID(a.ID)
	if got == nil || got.Dir != "/tmp/a" {
		t.Fatalf("ProjectByID(a) = %+v, want Dir=/tmp/a", got)
	}
	got = c.ProjectByID(b.ID)
	if got == nil || got.Dir != "/tmp/b" {
		t.Fatalf("ProjectByID(b) = %+v, want Dir=/tmp/b", got)
	}
	if c.ProjectByID("nonexistent") != nil {
		t.Errorf("ProjectByID(nonexistent) should return nil")
	}
	// Returned value must be a copy: mutating it does not affect the slice.
	got.Dir = "/tmp/MUTATED"
	again := c.ProjectByID(a.ID)
	if again.Dir != "/tmp/a" {
		t.Errorf("ProjectByID returned a live pointer, got Dir=%q after mutation", again.Dir)
	}
}

// The project just touched heads the MRU even when the clock has not moved
// past the newest stamp: two touches within Windows' clock granularity read
// the same time, and a stamp from a skewed clock can sit in the future.
func TestMRU_TheProjectJustTouchedLeadsWhateverTheClockSays(t *testing.T) {
	c := NewConfig()
	a := c.AddProject("/tmp/a")
	c.RecentProjects[0].LastOpened = time.Now().UTC().Add(time.Hour)
	b := c.AddProject("/tmp/b")
	if c.RecentProjects[0].ID != b.ID {
		t.Fatalf("MRU head after adding b = %q, want b %q", c.RecentProjects[0].ID, b.ID)
	}
	if !c.SetCurrentProject(a.ID) || c.RecentProjects[0].ID != a.ID {
		t.Fatalf("MRU head after switching to a = %q, want a %q", c.RecentProjects[0].ID, a.ID)
	}
}

// A clock that reads the same instant at every touch, as Windows' does
// within its granularity: each of the five LastOpened writes (add, re-add,
// cloud add, cloud re-add, switch) still puts its project at the MRU head,
// and the order survives a save and load. The frozen instant sits in the
// future, so a write that bypasses the config's clock stamps an earlier
// time and loses the head.
func TestMRU_AFrozenClockStillOrdersEveryTouchAcrossARoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	frozen := time.Date(2100, 1, 2, 3, 4, 5, 0, time.UTC)
	c := NewConfig()
	c.path = path
	c.now = func() time.Time { return frozen }

	head := func(step, want string) {
		t.Helper()
		if got := c.RecentProjects[0].ID; got != want {
			t.Fatalf("after %s: MRU head = %q, want %q", step, got, want)
		}
		if c.CurrentProjectID != want {
			t.Fatalf("after %s: CurrentProjectID = %q, want %q", step, c.CurrentProjectID, want)
		}
	}
	// Each new-entry write follows an entry already stamped by the frozen
	// clock, so either one bypassing it shows.
	a := c.AddProject(filepath.Join(dir, "a"))
	// The first stamp is the frozen instant itself: the touch reads the
	// config's clock, so the steps below exercise the same-tick case.
	if got := c.RecentProjects[0].LastOpened; !got.Equal(frozen) {
		t.Fatalf("first stamp = %v, want the frozen instant %v", got, frozen)
	}
	cloud := c.AddCloudConnection("https://cloud.example", "user-1", "u@example.com", "")
	head("adding the cloud connection", cloud.ID)
	b := c.AddProject(filepath.Join(dir, "b"))
	head("adding b", b.ID)
	if !c.SetCurrentProject(a.ID) {
		t.Fatalf("SetCurrentProject(%q) = false", a.ID)
	}
	head("switching to a", a.ID)
	c.AddProject(filepath.Join(dir, "b"))
	head("re-adding b", b.ID)
	c.AddCloudConnection("https://cloud.example", "user-1", "u@example.com", "")
	head("re-adding the cloud connection", cloud.ID)

	want := []string{cloud.ID, b.ID, a.ID}
	if err := c.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := loadConfigFrom(path)
	if err != nil {
		t.Fatalf("loadConfigFrom: %v", err)
	}
	if len(got.RecentProjects) != len(want) {
		t.Fatalf("reloaded %d projects, want %d", len(got.RecentProjects), len(want))
	}
	for i, id := range want {
		if got.RecentProjects[i].ID != id {
			t.Fatalf("reloaded MRU[%d] = %q, want %q", i, got.RecentProjects[i].ID, id)
		}
		if i > 0 && !got.RecentProjects[i-1].LastOpened.After(got.RecentProjects[i].LastOpened) {
			t.Fatalf("reloaded stamps tie or invert at %d: %v then %v; the order would rest on file position",
				i, got.RecentProjects[i-1].LastOpened, got.RecentProjects[i].LastOpened)
		}
	}
}

// The floor reads every stamp, not the head alone: a config written out of
// order (by hand, or by another writer) keeps its newest stamp elsewhere,
// and the project touched next still leads.
func TestMRU_TheTouchedProjectLeadsAnOutOfOrderList(t *testing.T) {
	frozen := time.Date(2100, 1, 2, 3, 4, 5, 0, time.UTC)
	c := NewConfig()
	c.now = func() time.Time { return frozen }
	c.RecentProjects = []Project{
		{ID: "older", Kind: ProjectKindLocal, Dir: "/x/older", LastOpened: frozen.Add(-time.Hour)},
		{ID: "newest", Kind: ProjectKindLocal, Dir: "/x/newest", LastOpened: frozen.Add(time.Hour)},
		{ID: "touched", Kind: ProjectKindLocal, Dir: "/x/touched", LastOpened: frozen.Add(-2 * time.Hour)},
	}
	if !c.SetCurrentProject("touched") {
		t.Fatalf("SetCurrentProject(touched) = false")
	}
	if got := c.RecentProjects[0].ID; got != "touched" {
		t.Fatalf("MRU head = %q, want touched (the newest stamp sat at index 1)", got)
	}
}

// A stamp at the last instant JSON can hold is no floor: following it would
// stamp year 10000 and every later Save would fail to marshal the config.
func TestMRU_AStampAtTheLastMarshalableInstantDoesNotBreakSave(t *testing.T) {
	c := NewConfig()
	c.path = filepath.Join(t.TempDir(), "config.json")
	c.RecentProjects = []Project{
		{ID: "corrupt", Kind: ProjectKindLocal, Dir: "/x/corrupt", LastOpened: latestStamp},
	}
	p := c.AddProject("/x/touched")
	if y := p.LastOpened.Year(); y > 9999 {
		t.Fatalf("touched stamp = %v, year %d cannot be marshalled", p.LastOpened, y)
	}
	if err := c.Save(); err != nil {
		t.Fatalf("Save after touching past a year-9999 stamp: %v", err)
	}
}

// A loaded stamp keeps the offset it was written with. The floor follows it
// as a UTC instant: one nanosecond past 9999-12-31T23:59:59.999999999+14:00
// is still 9999 in UTC, but year 10000 in +14:00, which Save cannot marshal.
func TestMRU_AFloorPastAnOffsetStampIsWrittenInUTC(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	const stamp = "9999-12-31T23:59:59.999999999+14:00"
	data := `{"version":2,"recent_projects":[{"id":"offset","kind":"local","dir":"/x/offset","last_opened":"` + stamp + `"}]}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	c, err := loadConfigFrom(path)
	if err != nil {
		t.Fatalf("loadConfigFrom: %v", err)
	}
	c.now = func() time.Time { return time.Date(2100, 1, 2, 3, 4, 5, 0, time.UTC) }
	p := c.AddProject("/x/touched")
	if c.RecentProjects[0].ID != p.ID {
		t.Fatalf("MRU head = %q, want the touched project %q", c.RecentProjects[0].ID, p.ID)
	}
	if err := c.Save(); err != nil {
		t.Fatalf("Save after touching past a %s stamp (touched stamp %v): %v", stamp, p.LastOpened, err)
	}
}

func TestSetCurrentProject_BumpsLastOpened(t *testing.T) {
	c := NewConfig()
	a := c.AddProject("/tmp/a")
	b := c.AddProject("/tmp/b")
	if c.RecentProjects[0].ID != b.ID {
		t.Fatalf("setup: MRU head should be b")
	}
	if !c.SetCurrentProject(a.ID) {
		t.Fatal("SetCurrentProject returned false")
	}
	if c.RecentProjects[0].ID != a.ID {
		t.Errorf("MRU head after switch = %q, want %q", c.RecentProjects[0].ID, a.ID)
	}
}

func TestMigrateConfig_FromV0(t *testing.T) {
	// v0 docs have Version=0 and possibly missing defaults.
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	raw := `{
		"recent_projects": [],
		"current_project_id": ""
	}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := loadConfigFrom(path)
	if err != nil {
		t.Fatalf("loadConfigFrom: %v", err)
	}
	// A v0 doc migrates all the way to the current schema version.
	if c.Version != configSchemaVersion {
		t.Errorf("Version after migrate = %d, want %d", c.Version, configSchemaVersion)
	}
	if c.Window.Width != 1400 || c.Window.Height != 900 {
		t.Errorf("window defaults not applied: %+v", c.Window)
	}
	if c.Updater.Channel != ChannelStable {
		t.Errorf("updater channel default not applied: %q", c.Updater.Channel)
	}
}

func TestMigrateConfig_V1ToV2_StampsLocalKind(t *testing.T) {
	// A v1 doc held only local projects with no Kind field. Migration must
	// stamp them local and bump to v2, without touching other fields.
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	raw := `{
		"version": 1,
		"recent_projects": [
			{"id": "p1", "name": "alpha", "dir": "/tmp/alpha"},
			{"id": "p2", "name": "beta", "dir": "/tmp/beta"}
		],
		"current_project_id": "p1"
	}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := loadConfigFrom(path)
	if err != nil {
		t.Fatalf("loadConfigFrom: %v", err)
	}
	if c.Version != configSchemaVersion {
		t.Errorf("Version after migrate = %d, want %d", c.Version, configSchemaVersion)
	}
	for _, p := range c.RecentProjects {
		if p.Kind != ProjectKindLocal {
			t.Errorf("project %q Kind = %q, want %q", p.ID, p.Kind, ProjectKindLocal)
		}
		if p.IsCloud() {
			t.Errorf("migrated local project %q reports IsCloud()", p.ID)
		}
	}
	if c.CurrentProjectID != "p1" {
		t.Errorf("CurrentProjectID = %q, want p1 (unchanged)", c.CurrentProjectID)
	}
}

func TestAddCloudConnection(t *testing.T) {
	c := NewConfig()
	p := c.AddCloudConnection("https://cloud.example.io", "user-1", "a@b.io", "")
	if !p.IsCloud() {
		t.Fatalf("AddCloudConnection produced non-cloud entry: %+v", p)
	}
	if p.Name != "cloud.example.io" {
		t.Errorf("derived name = %q, want host cloud.example.io", p.Name)
	}
	if p.CloudURL != "https://cloud.example.io" || p.CloudUserID != "user-1" || p.CloudEmail != "a@b.io" {
		t.Errorf("cloud fields not set: %+v", p)
	}
	if c.CurrentProjectID != p.ID {
		t.Errorf("cloud connection did not become current: %q vs %q", c.CurrentProjectID, p.ID)
	}
	// Re-adding the same (url,user) refreshes rather than duplicating.
	p2 := c.AddCloudConnection("https://cloud.example.io", "user-1", "new@b.io", "My Cloud")
	if p2.ID != p.ID {
		t.Errorf("re-add produced new ID %q, want stable %q", p2.ID, p.ID)
	}
	if len(c.RecentProjects) != 1 {
		t.Errorf("re-add duplicated entry: %d projects", len(c.RecentProjects))
	}
	if got := c.ProjectByID(p.ID); got == nil || got.CloudEmail != "new@b.io" || got.Name != "My Cloud" {
		t.Errorf("re-add did not refresh email/name: %+v", got)
	}
	// A different user on the same URL is a distinct connection.
	p3 := c.AddCloudConnection("https://cloud.example.io", "user-2", "c@b.io", "")
	if p3.ID == p.ID || len(c.RecentProjects) != 2 {
		t.Errorf("distinct user should add a second connection; got %d projects", len(c.RecentProjects))
	}
}

func TestSave_AtomicConcurrent(t *testing.T) {
	// Two parallel Save calls must never produce a corrupt file. We don't
	// verify the final content (the winner is non-deterministic), only
	// that the file always parses cleanly.
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	c := NewConfig()
	c.path = path
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.AddProject(filepath.Join(dir, "p"))
			_ = c.Save()
		}()
	}
	wg.Wait()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var parsed Config
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Errorf("file unparseable after concurrent saves: %v", err)
	}
}
