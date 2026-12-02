package cli

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/SocialGouv/iterion/pkg/bundle"
)

const pushTestMain = "workflow main:\n  entry: done\n"

// botStoreDouble is the team bot store's GET and PUT as the server answers
// them: 404 for an absent slug, the stored id/version/digests otherwise.
type botStoreDouble struct {
	mu     sync.Mutex
	stored map[string]bool
	puts   []map[string]any
	paths  []string
}

func (d *botStoreDouble) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		defer d.mu.Unlock()
		slug := strings.TrimPrefix(r.URL.Path, "/api/teams/t1/bot-sources/")
		switch r.Method {
		case http.MethodGet:
			if !d.stored[slug] {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"error":"bot source not found"}`)
				return
			}
			_, _ = io.WriteString(w, `{"id":"bot-id-1","version":3,"file_sha256":{"main.bot":"abc"}}`)
		case http.MethodPut:
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode PUT body: %v", err)
			}
			d.puts = append(d.puts, body)
			d.paths = append(d.paths, r.URL.Path)
			_, _ = io.WriteString(w, `{"version":4,"warnings":["a server warning"]}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
}

func newPushTestClient(t *testing.T, d *botStoreDouble) *RemoteClient {
	t.Helper()
	srv := httptest.NewServer(d.handler(t))
	t.Cleanup(srv.Close)
	return &RemoteClient{cfg: RemoteConfig{BaseURL: srv.URL, Token: "tok"}, http: srv.Client()}
}

func writeBundleDir(t *testing.T, name string, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	for rel, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func writeBotz(t *testing.T, name string, files map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for rel, content := range files {
		f, err := zw.Create(rel)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(f, content); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRemoteBotsPush_CreatesFromADirectory(t *testing.T) {
	d := &botStoreDouble{stored: map[string]bool{}}
	c := newPushTestClient(t, d)
	dir := writeBundleDir(t, "triage-bot", map[string]string{"main.bot": pushTestMain, "prompts/p.md": "# p\n"})
	var out bytes.Buffer
	if err := RemoteBotsPush(context.Background(), c, &Printer{W: &out}, dir, RemoteBotsPushOptions{Team: "t1"}); err != nil {
		t.Fatalf("push: %v", err)
	}
	if len(d.puts) != 1 || d.paths[0] != "/api/teams/t1/bot-sources/triage-bot" {
		t.Fatalf("PUTs = %v to %v, want one to the directory-named slug", d.puts, d.paths)
	}
	files, _ := d.puts[0]["files"].(map[string]any)
	if files["prompts/p.md"] != "# p\n" || files["main.bot"] != pushTestMain {
		t.Fatalf("pushed files = %v, want the directory's", files)
	}
	if _, ok := d.puts[0]["version"]; ok {
		t.Fatalf("a creation carried a version: %v", d.puts[0])
	}
	if !strings.Contains(out.String(), `"version": 4`) {
		t.Fatalf("output = %q, want the server's answer", out.String())
	}
}

func TestRemoteBotsPush_ReadsABotzAndNamesItByItsManifest(t *testing.T) {
	d := &botStoreDouble{stored: map[string]bool{}}
	c := newPushTestClient(t, d)
	botz := writeBotz(t, "whatever.botz", map[string]string{"main.bot": pushTestMain, "manifest.yaml": "name: from-manifest\ndescription: d\n"})
	if err := RemoteBotsPush(context.Background(), c, &Printer{W: io.Discard}, botz, RemoteBotsPushOptions{Team: "t1"}); err != nil {
		t.Fatalf("push: %v", err)
	}
	if len(d.paths) != 1 || d.paths[0] != "/api/teams/t1/bot-sources/from-manifest" {
		t.Fatalf("PUT paths = %v, want the manifest-named slug", d.paths)
	}
	files, _ := d.puts[0]["files"].(map[string]any)
	if files["main.bot"] != pushTestMain {
		t.Fatalf("pushed files = %v, want the archive's", files)
	}
}

func TestRemoteBotsPush_AnExistingBotNeedsReplace(t *testing.T) {
	d := &botStoreDouble{stored: map[string]bool{"triage-bot": true}}
	c := newPushTestClient(t, d)
	dir := writeBundleDir(t, "triage-bot", map[string]string{"main.bot": pushTestMain})
	err := RemoteBotsPush(context.Background(), c, &Printer{W: io.Discard}, dir, RemoteBotsPushOptions{Team: "t1"})
	if err == nil || !strings.Contains(err.Error(), "--replace") {
		t.Fatalf("push over an existing bot = %v, want a refusal naming --replace", err)
	}
	if len(d.puts) != 0 {
		t.Fatalf("the refused push wrote: %v", d.puts)
	}
	if err := RemoteBotsPush(context.Background(), c, &Printer{W: io.Discard}, dir, RemoteBotsPushOptions{Team: "t1", Replace: true}); err != nil {
		t.Fatalf("push --replace: %v", err)
	}
	if len(d.puts) != 1 {
		t.Fatalf("PUTs = %d, want 1", len(d.puts))
	}
	put := d.puts[0]
	digests, _ := put["stored_sha256"].(map[string]any)
	if put["id"] != "bot-id-1" || put["version"] != float64(3) || digests["main.bot"] != "abc" {
		t.Fatalf("replace PUT = %v, want the id, version and digests its read issued", put)
	}
}

func TestRemoteBotsPush_RefusesAnInvalidSlug(t *testing.T) {
	d := &botStoreDouble{stored: map[string]bool{}}
	c := newPushTestClient(t, d)
	dir := writeBundleDir(t, "Bad Name", map[string]string{"main.bot": pushTestMain})
	if err := RemoteBotsPush(context.Background(), c, &Printer{W: io.Discard}, dir, RemoteBotsPushOptions{Team: "t1"}); err == nil || !strings.Contains(err.Error(), "--slug") {
		t.Fatalf("push of an invalid slug = %v, want a refusal naming --slug", err)
	}
}

// A pushed directory never follows a symlink: a link to a file outside the
// bundle, or to the pushing process's environment, is refused by name and
// nothing is sent.
func TestRemoteBotsPush_RefusesASymlinkInTheBundle(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("TOKEN=leaked\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"a file outside": outside, "/proc/self/environ": "/proc/self/environ"} {
		t.Run(name, func(t *testing.T) {
			d := &botStoreDouble{stored: map[string]bool{}}
			c := newPushTestClient(t, d)
			dir := writeBundleDir(t, "linked-bot", map[string]string{"main.bot": pushTestMain})
			if err := os.Symlink(target, filepath.Join(dir, "notes.md")); err != nil {
				t.Skipf("symlink unavailable: %v", err)
			}
			err := RemoteBotsPush(context.Background(), c, &Printer{W: io.Discard}, dir, RemoteBotsPushOptions{Team: "t1"})
			if err == nil || !strings.Contains(err.Error(), "notes.md is a symlink") {
				t.Fatalf("push = %v, want the symlink refused by name", err)
			}
			if len(d.puts) != 0 {
				t.Fatalf("the refused push sent %d PUTs", len(d.puts))
			}
		})
	}
}

// A .botz expanding past what one bot source holds stops at the store's cap
// while it extracts, before it fills the disk.
func TestRemoteBotsPush_ABotzBombStopsAtTheStoreCap(t *testing.T) {
	d := &botStoreDouble{stored: map[string]bool{}}
	c := newPushTestClient(t, d)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	f, err := zw.Create("prompts/bomb.md")
	if err != nil {
		t.Fatal(err)
	}
	chunk := make([]byte, 1<<20)
	for i := 0; i < 64; i++ {
		if _, err := f.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "bomb.botz")
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	err = RemoteBotsPush(context.Background(), c, &Printer{W: io.Discard}, path, RemoteBotsPushOptions{Team: "t1"})
	if err == nil || !strings.Contains(err.Error(), "add up to more than 6291456 bytes (MaxBytes)") {
		t.Fatalf("push of a 64 MiB bomb = %v, want the store cap's refusal while extracting", err)
	}
	if len(d.puts) != 0 {
		t.Fatalf("the refused push sent %d PUTs", len(d.puts))
	}
}

// A .botz `iterion pack` wrote from a bot directory holding node_modules/
// (PackDir keeps it) reads back as the directory does: the store-bound
// extraction skips what ReadBundleDir skips, so the 600 entries of the tree
// count against no cap.
func TestRemoteBotsPush_ABotzReadsBackAsItsDirectory(t *testing.T) {
	files := map[string]string{"main.bot": "workflow main:\n  entry: done\n", "tools/run.js": "require('left-pad')\n"}
	for i := 0; i < 600; i++ {
		files[fmt.Sprintf("node_modules/pkg%03d/index.js", i)] = "module.exports = 1\n"
	}
	dir := writeBundleDir(t, "nm", files)
	botz := filepath.Join(t.TempDir(), "nm.botz")
	if _, err := bundle.PackDir(dir, botz); err != nil {
		t.Fatal(err)
	}
	fromDir, _, err := readBundleSource(dir)
	if err != nil {
		t.Fatalf("readBundleSource(dir) = %v", err)
	}
	fromBotz, _, err := readBundleSource(botz)
	if err != nil {
		t.Fatalf("readBundleSource(.botz) = %v, want it read like its directory", err)
	}
	if !maps.Equal(fromBotz, fromDir) || len(fromDir) != 2 {
		t.Fatalf(".botz files = %d, directory files = %d; want the same two", len(fromBotz), len(fromDir))
	}
}
