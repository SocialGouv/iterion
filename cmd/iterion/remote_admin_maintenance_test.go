package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"
)

type maintenanceCall struct{ method, path, body string }

const armedRecord = `{"fence_launches":true,"reason":"v8 migration window","updated_at":"2026-12-01T18:00:00Z","updated_by":"admin-1"}`

// runMaintenanceAdmin runs `maintenance <args>` against a server answering
// status/body, and returns the requests it received, stdout and the error.
func runMaintenanceAdmin(t *testing.T, args []string, asJSON bool, status int, body string) ([]maintenanceCall, string, error) {
	t.Helper()
	var mu sync.Mutex
	var calls []maintenanceCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		mu.Lock()
		calls = append(calls, maintenanceCall{r.Method, r.URL.EscapedPath(), string(b)})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ITERION_REMOTE_URL", srv.URL)
	t.Setenv("ITERION_REMOTE_TOKEN", "test-maintenance-token")
	previous := jsonOutput
	jsonOutput = asJSON
	t.Cleanup(func() { jsonOutput = previous })
	root := &cobra.Command{Use: "admin", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(newRemoteAdminMaintenanceCmd())
	root.SetArgs(append([]string{"maintenance"}, args...))
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	var err error
	out := captureStdoutAllowingError(t, func() error { err = root.Execute(); return err })
	mu.Lock()
	defer mu.Unlock()
	return append([]maintenanceCall(nil), calls...), out, err
}

// Each write sends the explicit boolean its verb names and the trimmed
// reason, on the admin route; status reads that route with no body.
func TestMaintenanceCLITransport(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want maintenanceCall
	}{
		{"status", []string{"status"}, maintenanceCall{"GET", "/api/admin/settings/maintenance", ""}},
		{"fence", []string{"fence", "--reason", "  v8 migration window  "}, maintenanceCall{"PUT", "/api/admin/settings/maintenance", `{"fence_launches":true,"reason":"v8 migration window"}`}},
		{"lift", []string{"lift", "--reason", "migration done"}, maintenanceCall{"PUT", "/api/admin/settings/maintenance", `{"fence_launches":false,"reason":"migration done"}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, out, err := runMaintenanceAdmin(t, tc.args, true, http.StatusOK, armedRecord)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, []maintenanceCall{tc.want}) {
				t.Fatalf("transport = %+v, want %+v", got, tc.want)
			}
			var answer map[string]any
			if err := json.Unmarshal([]byte(out), &answer); err != nil || answer["reason"] != "v8 migration window" || answer["updated_by"] != "admin-1" {
				t.Fatalf("--json output = %q (%v), want the server's record as sent", out, err)
			}
		})
	}
}

// A missing or blank reason, or a stray argument, is refused before any
// request reaches the server.
func TestMaintenanceCLIRefusesBeforeHTTP(t *testing.T) {
	for _, args := range [][]string{
		{"fence"}, {"lift"},
		{"fence", "--reason", ""}, {"fence", "--reason", "   "}, {"lift", "--reason", "\t\n"},
		{"fence", "--reason", "ok", "extra"}, {"status", "extra"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			got, _, err := runMaintenanceAdmin(t, args, true, http.StatusOK, armedRecord)
			if err == nil || len(got) != 0 {
				t.Fatalf("invalid invocation sent %+v, err=%v", got, err)
			}
		})
	}
	_, _, err := runMaintenanceAdmin(t, []string{"fence", "--reason", " "}, true, http.StatusOK, armedRecord)
	if err == nil || !strings.Contains(err.Error(), "--reason must not be blank") {
		t.Fatalf("blank reason error = %v, want it to name --reason", err)
	}
}

// The server's refusals surface with their status and message: the store
// down (503), a rejected body (400), no credential (401), not a super-admin
// (403).
func TestMaintenanceCLIServerRefusals(t *testing.T) {
	for _, tc := range []struct {
		status int
		msg    string
	}{
		{http.StatusServiceUnavailable, "write maintenance.fence_launches: store offline"},
		{http.StatusBadRequest, "maintenance requires fence_launches (boolean) and a nonempty reason"},
		{http.StatusUnauthorized, "authentication required"},
		{http.StatusForbidden, "super-admin required"},
	} {
		for _, args := range [][]string{{"status"}, {"fence", "--reason", "window"}, {"lift", "--reason", "done"}} {
			t.Run(strings.Join(args, " ")+" "+http.StatusText(tc.status), func(t *testing.T) {
				body, _ := json.Marshal(map[string]string{"error": tc.msg})
				got, out, err := runMaintenanceAdmin(t, args, false, tc.status, string(body))
				if err == nil {
					t.Fatalf("HTTP %d answered success, output %q", tc.status, out)
				}
				if !strings.Contains(err.Error(), "HTTP "+strconv.Itoa(tc.status)) || !strings.Contains(err.Error(), tc.msg) {
					t.Fatalf("error = %v, want HTTP %d and %q", err, tc.status, tc.msg)
				}
				if len(got) != 1 {
					t.Fatalf("%d request(s), want exactly 1", len(got))
				}
				if strings.Contains(out, "maintenance fence") {
					t.Fatalf("a refusal printed a record: %q", out)
				}
			})
		}
	}
}

// The human summary states the fence, its instant, reason and author.
func TestMaintenanceCLIHumanStatus(t *testing.T) {
	_, out, err := runMaintenanceAdmin(t, []string{"status"}, false, http.StatusOK, armedRecord)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"armed — new launches are refused", "2026-12-01T18:00:00Z", "v8 migration window", "admin-1"} {
		if !strings.Contains(out, want) {
			t.Fatalf("status output %q lacks %q", out, want)
		}
	}
	_, out, err = runMaintenanceAdmin(t, []string{"status"}, false, http.StatusOK, `{"fence_launches":false,"reason":"","updated_at":"0001-01-01T00:00:00Z"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "disarmed — new launches are admitted") || !strings.Contains(out, "never set") {
		t.Fatalf("never-set status output = %q", out)
	}
}

func TestMaintenanceCLIRegistration(t *testing.T) {
	for _, path := range [][]string{{"remote", "admin", "maintenance", "status"}, {"remote", "admin", "maintenance", "fence"}, {"remote", "admin", "maintenance", "lift"}} {
		cmd, rest, err := rootCmd.Find(path)
		if err != nil || len(rest) != 0 || cmd.RunE == nil {
			t.Fatalf("unreachable %v: %v %v", path, rest, err)
		}
	}
}
