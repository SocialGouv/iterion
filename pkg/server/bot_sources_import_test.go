package server

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/botsource"
	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/store"
)

// zipArchive builds a .botz (zip) holding files, in-test.
func zipArchive(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		f, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := f.Write(content); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

// importBot posts archive to the import route of slug as the identity id.
func importBot(t *testing.T, s *Server, id auth.Identity, slug string, archive []byte, replace bool) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", slug+".botz")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(archive); err != nil {
		t.Fatal(err)
	}
	if replace {
		if err := mw.WriteField("replace", "true"); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/api/teams/t1/bot-sources/"+slug+"/import", &body).WithContext(auth.WithIdentity(context.Background(), id))
	r.Header.Set("Content-Type", mw.FormDataContentType())
	r.SetPathValue("id", "t1")
	r.SetPathValue("slug", slug)
	w := httptest.NewRecorder()
	s.handleImportBotSource(w, r)
	return w
}

func storedBot(t *testing.T, s *Server, slug string) (botsource.BotSource, bool) {
	t.Helper()
	bs, err := s.botSources.GetBySlug(store.WithTenant(context.Background(), "t1"), "t1", slug)
	if err != nil {
		return botsource.BotSource{}, false
	}
	return bs, true
}

func TestBotSourceImport_CreatesTheBotFromAZip(t *testing.T) {
	s, editor, _ := newBotSourceTestServer(t)
	archive := zipArchive(t, map[string][]byte{
		botsource.MainBotFile: []byte(testBotMain),
		"prompts/help.md":     []byte("# help\n"),
	})
	w := importBot(t, s, editor, "imported", archive, false)
	if w.Code != http.StatusOK {
		t.Fatalf("import = %d: %s", w.Code, w.Body.String())
	}
	var view botSourceView
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.Version != 1 || view.FileSHA256["prompts/help.md"] == "" {
		t.Fatalf("import answered %+v, want version 1 with each file's digest", view)
	}
	bs, ok := storedBot(t, s, "imported")
	if !ok || bs.Files["prompts/help.md"] != "# help\n" {
		t.Fatalf("stored bundle = %+v (found %v), want the archive's files", bs.Files, ok)
	}
}

func TestBotSourceImport_RefusesATraversalEntry(t *testing.T) {
	s, editor, _ := newBotSourceTestServer(t)
	archive := zipArchive(t, map[string][]byte{
		botsource.MainBotFile: []byte(testBotMain),
		"../x":                []byte("escaped"),
	})
	w := importBot(t, s, editor, "trav", archive, false)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("a ../x entry = %d: %s, want 400", w.Code, w.Body.String())
	}
	if _, ok := storedBot(t, s, "trav"); ok {
		t.Fatal("an archive with a traversal entry was stored")
	}
}

func TestBotSourceImport_RefusesANonUTF8File(t *testing.T) {
	s, editor, _ := newBotSourceTestServer(t)
	archive := zipArchive(t, map[string][]byte{
		botsource.MainBotFile: []byte(testBotMain),
		"prompts/bin.md":      {0xff, 0xfe, 0x00, 0x01},
	})
	w := importBot(t, s, editor, "binary", archive, false)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "UTF-8") {
		t.Fatalf("a non-UTF-8 file = %d: %s, want 400 naming UTF-8", w.Code, w.Body.String())
	}
}

func TestBotSourceImport_AnExistingSlugNeedsReplace(t *testing.T) {
	s, editor, _ := newBotSourceTestServer(t)
	first := zipArchive(t, map[string][]byte{botsource.MainBotFile: []byte(testBotMain)})
	if w := importBot(t, s, editor, "dup", first, false); w.Code != http.StatusOK {
		t.Fatalf("first import = %d: %s", w.Code, w.Body.String())
	}
	second := zipArchive(t, map[string][]byte{
		botsource.MainBotFile: []byte(testBotMain),
		"prompts/new.md":      []byte("# new\n"),
	})
	w := importBot(t, s, editor, "dup", second, false)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "replace=true") {
		t.Fatalf("re-import without replace = %d: %s, want 409 naming replace=true", w.Code, w.Body.String())
	}
	if bs, _ := storedBot(t, s, "dup"); bs.Version != 1 || bs.Files["prompts/new.md"] != "" {
		t.Fatalf("the refused import wrote: version %d, files %v", bs.Version, bs.Files)
	}

	w = importBot(t, s, editor, "dup", second, true)
	if w.Code != http.StatusOK {
		t.Fatalf("re-import with replace = %d: %s", w.Code, w.Body.String())
	}
	bs, _ := storedBot(t, s, "dup")
	if bs.Version != 2 || bs.Files["prompts/new.md"] != "# new\n" {
		t.Fatalf("replace stored version %d, files %v; want version 2 with the new file", bs.Version, bs.Files)
	}
}

func TestBotSourceImport_ACompileErrorIsRefused(t *testing.T) {
	s, editor, _ := newBotSourceTestServer(t)
	archive := zipArchive(t, map[string][]byte{botsource.MainBotFile: []byte("workflow main:\n  entry: nowhere\n")})
	w := importBot(t, s, editor, "broken", archive, false)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "does not compile") {
		t.Fatalf("a bot that does not compile = %d: %s, want 400 with the diagnostics", w.Code, w.Body.String())
	}
	if _, ok := storedBot(t, s, "broken"); ok {
		t.Fatal("a bot that does not compile was stored")
	}
}

func TestBotSourceImport_AnOversizedArchiveIs413(t *testing.T) {
	s, editor, _ := newBotSourceTestServer(t)
	s.cfg.MaxUploadSize = 4 << 10
	noise := make([]byte, 64<<10)
	if _, err := rand.Read(noise); err != nil {
		t.Fatal(err)
	}
	w := importBot(t, s, editor, "big", noise, false)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("an archive over the cap = %d: %s, want 413", w.Code, w.Body.String())
	}
}

func TestBotSourceImport_AViewerIsRefused(t *testing.T) {
	s, _, viewer := newBotSourceTestServer(t)
	archive := zipArchive(t, map[string][]byte{botsource.MainBotFile: []byte(testBotMain)})
	if w := importBot(t, s, viewer, "nope", archive, false); w.Code != http.StatusForbidden {
		t.Fatalf("a viewer's import = %d: %s, want 403", w.Code, w.Body.String())
	}
}

func TestBotSourceImport_WarnsWhenTheSlugIsNotTheManifestName(t *testing.T) {
	s, editor, _ := newBotSourceTestServer(t)
	archive := zipArchive(t, map[string][]byte{
		botsource.MainBotFile: []byte(testBotMain),
		"manifest.yaml":       []byte("name: other-name\ndescription: d\n"),
	})
	w := importBot(t, s, editor, "slugged", archive, false)
	if w.Code != http.StatusOK {
		t.Fatalf("import = %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `\"other-name\"`) {
		t.Fatalf("the response does not warn that the manifest names another bot: %s", w.Body.String())
	}
}

func TestBotSourceImport_RemovesItsExtractionDirectory(t *testing.T) {
	s, editor, _ := newBotSourceTestServer(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	archive := zipArchive(t, map[string][]byte{botsource.MainBotFile: []byte(testBotMain)})
	if w := importBot(t, s, editor, "cleaned", archive, false); w.Code != http.StatusOK {
		t.Fatalf("import = %d: %s", w.Code, w.Body.String())
	}
	// A refused archive leaves nothing behind either.
	bad := zipArchive(t, map[string][]byte{"prompts/bin.md": {0xff}})
	if w := importBot(t, s, editor, "refused", bad, false); w.Code != http.StatusBadRequest {
		t.Fatalf("refused import = %d: %s", w.Code, w.Body.String())
	}
	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "iterion-bot-import-") {
			t.Errorf("extraction directory %s survived the request", e.Name())
		}
	}
}

// folderPart is one file of a folder upload: its path in the folder and its
// raw bytes.
type folderPart struct {
	path    string
	content []byte
}

// importFolder posts parts as a folder upload (one `files` part each, the
// filename carrying the path), plus an archive part when archive is non-nil.
func importFolder(t *testing.T, s *Server, id auth.Identity, slug string, parts []folderPart, archive []byte) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for _, p := range parts {
		w, err := mw.CreateFormFile("files", p.path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(p.content); err != nil {
			t.Fatal(err)
		}
	}
	if archive != nil {
		w, err := mw.CreateFormFile("file", slug+".botz")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(archive); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/api/teams/t1/bot-sources/"+slug+"/import", &body).WithContext(auth.WithIdentity(context.Background(), id))
	r.Header.Set("Content-Type", mw.FormDataContentType())
	r.SetPathValue("id", "t1")
	r.SetPathValue("slug", slug)
	w := httptest.NewRecorder()
	s.handleImportBotSource(w, r)
	return w
}

func TestBotSourceImport_AFolderUploadKeepsItsPathsAndSkipsWhatABundleDoesNotHold(t *testing.T) {
	s, editor, _ := newBotSourceTestServer(t)
	w := importFolder(t, s, editor, "folder", []folderPart{
		{botsource.MainBotFile, []byte(testBotMain)},
		{"prompts/deep/help.md", []byte("# help\n")},
		{".git/config", []byte("[core]\n")},
		{".DS_Store", []byte{0x00, 0x00, 0x00, 0x01, 0xff, 0xfe}},
		{"prompts/.DS_Store", []byte{0xff}},
	}, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("folder import = %d: %s", w.Code, w.Body.String())
	}
	bs, ok := storedBot(t, s, "folder")
	if !ok || bs.Files["prompts/deep/help.md"] != "# help\n" || bs.Files[botsource.MainBotFile] != testBotMain {
		t.Fatalf("stored files = %v, want the folder's files at their paths", bs.Files)
	}
	for path := range bs.Files {
		if strings.HasPrefix(path, ".git/") || strings.HasSuffix(path, ".DS_Store") {
			t.Errorf("the folder import stored %s, which a bundle directory never holds", path)
		}
	}
}

func TestBotSourceImport_AFolderBinaryFileIsRefusedByName(t *testing.T) {
	s, editor, _ := newBotSourceTestServer(t)
	w := importFolder(t, s, editor, "binfolder", []folderPart{
		{botsource.MainBotFile, []byte(testBotMain)},
		{"assets/logo.png", []byte{0x89, 'P', 'N', 'G', 0xff, 0xfe, 0x00}},
	}, nil)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "assets/logo.png") || !strings.Contains(w.Body.String(), "UTF-8") {
		t.Fatalf("a binary folder file = %d: %s, want 400 naming assets/logo.png as not UTF-8", w.Code, w.Body.String())
	}
	if _, ok := storedBot(t, s, "binfolder"); ok {
		t.Fatal("a folder with a binary file was stored")
	}
}

func TestBotSourceImport_AFolderPathThatEscapesIsRefused(t *testing.T) {
	for _, bad := range []string{"../x", "prompts/../../x", "/etc/x", `prompts\x`, "prompts//x", "./x"} {
		t.Run(bad, func(t *testing.T) {
			s, editor, _ := newBotSourceTestServer(t)
			w := importFolder(t, s, editor, "escape", []folderPart{
				{botsource.MainBotFile, []byte(testBotMain)},
				{bad, []byte("escaped\n")},
			}, nil)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("folder part %q = %d: %s, want 400", bad, w.Code, w.Body.String())
			}
		})
	}
}

func TestBotSourceImport_AFolderPathSentTwiceIsRefused(t *testing.T) {
	s, editor, _ := newBotSourceTestServer(t)
	w := importFolder(t, s, editor, "twice", []folderPart{
		{botsource.MainBotFile, []byte(testBotMain)},
		{botsource.MainBotFile, []byte(testBotMain)},
	}, nil)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "twice") {
		t.Fatalf("a path sent twice = %d: %s, want 400", w.Code, w.Body.String())
	}
}

func TestBotSourceImport_TakesExactlyOneOfAnArchiveOrAFolder(t *testing.T) {
	s, editor, _ := newBotSourceTestServer(t)
	archive := zipArchive(t, map[string][]byte{botsource.MainBotFile: []byte(testBotMain)})
	both := importFolder(t, s, editor, "both", []folderPart{{botsource.MainBotFile, []byte(testBotMain)}}, archive)
	if both.Code != http.StatusBadRequest || !strings.Contains(both.Body.String(), "`file`") || !strings.Contains(both.Body.String(), "`files`") {
		t.Fatalf("an archive and a folder = %d: %s, want 400 naming both fields", both.Code, both.Body.String())
	}
	neither := importFolder(t, s, editor, "neither", nil, nil)
	if neither.Code != http.StatusBadRequest {
		t.Fatalf("an empty upload = %d: %s, want 400", neither.Code, neither.Body.String())
	}
}

// importBotFields posts archive to the import route of slug with extra form
// fields.
func importBotFields(t *testing.T, s *Server, id auth.Identity, slug string, archive []byte, fields map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", slug+".botz")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(archive); err != nil {
		t.Fatal(err)
	}
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/api/teams/t1/bot-sources/"+slug+"/import", &body).WithContext(auth.WithIdentity(context.Background(), id))
	r.Header.Set("Content-Type", mw.FormDataContentType())
	r.SetPathValue("id", "t1")
	r.SetPathValue("slug", slug)
	w := httptest.NewRecorder()
	s.handleImportBotSource(w, r)
	return w
}

// A small archive expanding to 250 MiB is stopped by the store's own cap
// while it extracts, not by the loader's global one after landing on disk.
func TestBotSourceImport_AZipBombStopsAtTheStoreCap(t *testing.T) {
	s, editor, _ := newBotSourceTestServer(t)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	f, err := zw.Create("prompts/bomb.md")
	if err != nil {
		t.Fatal(err)
	}
	chunk := make([]byte, 1<<20)
	for i := 0; i < 250; i++ {
		if _, err := f.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if buf.Len() > 512<<10 {
		t.Fatalf("the bomb is %d bytes, want a small archive", buf.Len())
	}
	w := importBot(t, s, editor, "bomb", buf.Bytes(), false)
	want := fmt.Sprintf("add up to more than %d bytes (MaxBytes)", botsource.MaxBundleBytes)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), want) {
		t.Fatalf("a 250 MiB zip bomb = %d: %s, want 400 naming %q", w.Code, w.Body.String(), want)
	}
}

func TestBotSourceImport_AnArchivePathPastTheBoundsIsRefused(t *testing.T) {
	s, editor, _ := newBotSourceTestServer(t)
	archive := zipArchive(t, map[string][]byte{
		botsource.MainBotFile: []byte(testBotMain),
		strings.Repeat("d/", bundle.MaxPathSegments) + "x.md": []byte("deep\n"),
	})
	w := importBot(t, s, editor, "deeparchive", archive, false)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "MaxPathSegments") {
		t.Fatalf("a 17-segment archive entry = %d: %s, want 400 naming MaxPathSegments", w.Code, w.Body.String())
	}
}

// A folder upload is weighed before anything is written: its part count,
// its bytes and each path's bounds.
func TestBotSourceImport_AFolderPastTheStoreCapsIsRefusedBeforeWriting(t *testing.T) {
	many := []folderPart{{botsource.MainBotFile, []byte(testBotMain)}}
	for i := 0; i < botsource.MaxBundleFiles; i++ {
		many = append(many, folderPart{fmt.Sprintf("prompts/p%03d.md", i), []byte("x\n")})
	}
	half := bytes.Repeat([]byte("a"), botsource.MaxBundleBytes/2+1)
	cases := map[string]struct {
		parts []folderPart
		want  string
	}{
		"513 files": {many, "invalid bot upload: the folder upload has more than 512 files the bundle keeps"},
		"6 MiB":     {[]folderPart{{botsource.MainBotFile, []byte(testBotMain)}, {"prompts/a.md", half}, {"prompts/b.md", half}}, "invalid bot upload: the folder upload is over the"},
		"17 segments": {[]folderPart{
			{botsource.MainBotFile, []byte(testBotMain)},
			{strings.Repeat("d/", bundle.MaxPathSegments) + "x.md", []byte("deep\n")},
		}, "invalid bot upload: file path of 17 segments"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s, editor, _ := newBotSourceTestServer(t)
			w := importFolder(t, s, editor, "bigfolder", tc.parts, nil)
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), tc.want) {
				t.Fatalf("folder upload = %d: %s, want 400 with %q", w.Code, w.Body.String(), tc.want)
			}
		})
	}
}

// A replace sent with the version and id the caller read is refused when the
// stored row has moved on, or is gone: the confirm dialog's decision is not
// carried over a teammate's write.
func TestBotSourceImport_AReplaceHonoursTheVersionAndIDItRead(t *testing.T) {
	s, editor, _ := newBotSourceTestServer(t)
	first := zipArchive(t, map[string][]byte{botsource.MainBotFile: []byte(testBotMain)})
	if w := importBot(t, s, editor, "pinned", first, false); w.Code != http.StatusOK {
		t.Fatalf("first import = %d: %s", w.Code, w.Body.String())
	}
	read, _ := storedBot(t, s, "pinned")
	teammate := zipArchive(t, map[string][]byte{botsource.MainBotFile: []byte(testBotMain), "prompts/mate.md": []byte("# mate\n")})
	if w := importBot(t, s, editor, "pinned", teammate, true); w.Code != http.StatusOK {
		t.Fatalf("teammate's replace = %d: %s", w.Code, w.Body.String())
	}
	mine := zipArchive(t, map[string][]byte{botsource.MainBotFile: []byte(testBotMain), "prompts/mine.md": []byte("# mine\n")})

	stale := importBotFields(t, s, editor, "pinned", mine, map[string]string{"replace": "true", "version": strconv.Itoa(read.Version), "id": read.ID})
	if stale.Code != http.StatusConflict {
		t.Fatalf("a replace pinned to v%d over v%d = %d: %s, want 409", read.Version, read.Version+1, stale.Code, stale.Body.String())
	}
	otherID := importBotFields(t, s, editor, "pinned", mine, map[string]string{"replace": "true", "version": strconv.Itoa(read.Version + 1), "id": "another-row"})
	if otherID.Code != http.StatusConflict {
		t.Fatalf("a replace pinned to another row's id = %d: %s, want 409", otherID.Code, otherID.Body.String())
	}
	if bs, _ := storedBot(t, s, "pinned"); bs.Files["prompts/mate.md"] == "" || bs.Files["prompts/mine.md"] != "" {
		t.Fatalf("a refused replace wrote over the teammate's edit: %v", bs.Files)
	}
	current, _ := storedBot(t, s, "pinned")
	ok := importBotFields(t, s, editor, "pinned", mine, map[string]string{"replace": "true", "version": strconv.Itoa(current.Version), "id": current.ID})
	if ok.Code != http.StatusOK {
		t.Fatalf("a replace pinned to the current row = %d: %s, want 200", ok.Code, ok.Body.String())
	}

	gone := importBotFields(t, s, editor, "never-stored", mine, map[string]string{"replace": "true", "version": "3", "id": "b1"})
	if gone.Code != http.StatusConflict {
		t.Fatalf("a replace pinned to a row that is gone = %d: %s, want 409", gone.Code, gone.Body.String())
	}
	if _, ok := storedBot(t, s, "never-stored"); ok {
		t.Fatal("a replace pinned to a row that is gone created one")
	}
	bad := importBotFields(t, s, editor, "pinned", mine, map[string]string{"replace": "true", "version": "v3"})
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("a non-numeric version = %d: %s, want 400", bad.Code, bad.Body.String())
	}
}

// A folder upload's parts the bundle reader skips are neither written nor
// counted: a folder holding a node_modules tree of more parts than the store
// holds files, one of them past the path bounds, imports as its bundle.
func TestBotSourceImport_AFolderTreeTheReaderSkipsIsNotCounted(t *testing.T) {
	parts := []folderPart{{botsource.MainBotFile, []byte(testBotMain)}, {"node_modules/" + strings.Repeat("d/", bundle.MaxPathSegments) + "deep.js", []byte("x\n")}}
	for i := 0; i < botsource.MaxBundleFiles+10; i++ {
		parts = append(parts, folderPart{fmt.Sprintf("node_modules/p%03d/index.js", i), []byte("module.exports = 1\n")})
	}
	s, editor, _ := newBotSourceTestServer(t)
	w := importFolder(t, s, editor, "nmfolder", parts, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("folder import = %d: %s, want the bundle imported", w.Code, w.Body.String())
	}
	if bs, ok := storedBot(t, s, "nmfolder"); !ok || len(bs.Files) != 1 {
		t.Fatalf("stored = %v (%v), want main.bot alone", bs.Files, ok)
	}
}

// The assistant's compile gate reads a LOCAL bundle at the local snapshot's
// caps, not the store's: a 601-file bundle the local snapshot launches passes
// the gate, and the same directory read for the store is refused.
func TestAssistantAuthoring_ALocalBundleIsReadAtTheSnapshotCaps(t *testing.T) {
	dir := t.TempDir()
	write := func(p, c string) {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, p), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(botsource.MainBotFile, testBotMain)
	for i := 0; i < botsource.MaxBundleFiles+88; i++ {
		write(fmt.Sprintf("knowledge/doc%03d.md", i), "# doc\n")
	}
	var snap bundle.Snapshot
	if err := snap.AddDir("b", dir); err != nil {
		t.Fatalf("the local snapshot refuses the bundle (%v) — the premise is a bundle it launches", err)
	}
	tgt := &authoringTarget{bundleDir: dir}
	if err := tgt.validateChangedBots(context.Background(), []authoringPreviewFile{{Scope: bundle.AuthoringScopeBundle, Path: botsource.MainBotFile, Operation: "update", Before: testBotMain, After: testBotMain}}); err != nil {
		t.Fatalf("the local authoring gate = %v, want the bundle compiled", err)
	}
	if _, err := botsource.ReadBundleDir(dir, botsource.StoreReadLimits); err == nil || !strings.Contains(err.Error(), "512-file limit") {
		t.Fatalf("the store read = %v, want the store's file cap", err)
	}
}
