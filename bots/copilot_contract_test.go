package bots

import (
	"strings"
	"testing"
)

func normalizedCopilotContract(source string) string {
	return strings.Join(strings.Fields(source), " ")
}

func requireCopilotContract(t *testing.T, owner, source string, fragments ...string) {
	t.Helper()
	normalized := normalizedCopilotContract(source)
	for _, fragment := range fragments {
		if !strings.Contains(normalized, normalizedCopilotContract(fragment)) {
			t.Errorf("%s contract is missing %q", owner, fragment)
		}
	}
}
