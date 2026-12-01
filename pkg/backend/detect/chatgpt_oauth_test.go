package detect

import (
	"context"
	"path/filepath"
	"testing"
)

// The openai row carries the ChatGPT subscription fact the review-family
// inventory reads: the login itself, not the codex CLI. A host with the
// login and no CLI holds the forfait; a host with the CLI and an api-key
// login does not; a host with both keeps it.
func TestOpenAIRowReportsTheChatGPTLoginNotTheCodexCLI(t *testing.T) {
	const chatGPTLogin = `{"auth_mode":"chatgpt","tokens":{"access_token":"a","account_id":"acct"}}`
	cases := []struct {
		name      string
		codexBin  string
		authJSON  string
		apiKey    string
		forbid    string
		wantOAuth bool
	}{
		{name: "a ChatGPT login without the codex CLI", authJSON: chatGPTLogin, wantOAuth: true},
		{name: "the codex CLI with an api-key login", codexBin: "/fake/codex", authJSON: `{"auth_mode":"apikey"}`},
		{name: "the codex CLI and a ChatGPT login", codexBin: "/fake/codex", authJSON: chatGPTLogin, wantOAuth: true},
		{name: "a ChatGPT login behind OPENAI_API_KEY", authJSON: chatGPTLogin, apiKey: "sk-witness", wantOAuth: true},
		{name: "an OPENAI_API_KEY alone", apiKey: "sk-witness"},
		{name: "a ChatGPT login the subscription switch refuses", authJSON: chatGPTLogin, forbid: "1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolateEnv(t)
			t.Setenv("ITERION_FORBID_SUBSCRIPTION_OAUTH", tc.forbid)
			t.Setenv("OPENAI_API_KEY", tc.apiKey)
			stubBinary(t, &findCodexBinary, tc.codexBin)
			dir := t.TempDir()
			t.Setenv("CODEX_HOME", dir)
			if tc.authJSON != "" {
				writeFile(t, filepath.Join(dir, "auth.json"), tc.authJSON)
			}

			r := Detect(context.Background())
			row := findProvider(t, r, "openai")
			if row.ChatGPTOAuth != tc.wantOAuth {
				t.Errorf("openai row ChatGPTOAuth = %v, want %v (codex CLI found: %v)",
					row.ChatGPTOAuth, tc.wantOAuth, findBackend(t, r, BackendCodex).BinaryFound)
			}
		})
	}
}
