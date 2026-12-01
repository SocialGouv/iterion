package detect

import (
	"context"
	"path/filepath"
	"testing"
)

// The openai row is the credential fact the review-family inventory reads for
// the gpt family: OPENAI_API_KEY or a ChatGPT-mode login in the Codex
// auth.json, whether or not a codex CLI is installed. The codex CLI beside an
// api-key login or a blob the bridge refuses is no openai credential.
func TestOpenAIRowIsTheCredentialNotTheCodexCLI(t *testing.T) {
	const chatGPTLogin = `{"auth_mode":"chatgpt","tokens":{"access_token":"a","account_id":"acct"}}`
	cases := []struct {
		name     string
		codexBin string
		authJSON string
		apiKey   string
		want     bool
	}{
		{name: "a ChatGPT login without the codex CLI", authJSON: chatGPTLogin, want: true},
		{name: "the codex CLI and a ChatGPT login", codexBin: "/fake/codex", authJSON: chatGPTLogin, want: true},
		{name: "the codex CLI with an api-key login", codexBin: "/fake/codex", authJSON: `{"auth_mode":"apikey"}`},
		{name: "the codex CLI with a login missing its account id", codexBin: "/fake/codex", authJSON: `{"auth_mode":"chatgpt","tokens":{"access_token":"a"}}`},
		{name: "an OPENAI_API_KEY alone", apiKey: "sk-witness", want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolateEnv(t)
			t.Setenv("OPENAI_API_KEY", tc.apiKey)
			stubBinary(t, &findCodexBinary, tc.codexBin)
			dir := t.TempDir()
			t.Setenv("CODEX_HOME", dir)
			if tc.authJSON != "" {
				writeFile(t, filepath.Join(dir, "auth.json"), tc.authJSON)
			}

			r := Detect(context.Background())
			if got := findProvider(t, r, "openai").Available; got != tc.want {
				t.Errorf("openai row Available = %v, want %v (codex CLI found: %v)",
					got, tc.want, findBackend(t, r, BackendCodex).BinaryFound)
			}
		})
	}
}
