package apikit

import (
	"fmt"
	"os"
	"path/filepath"
)

const maxSanitizedLength = 80

// userHomeDir resolves the user's home the way the platform names it: HOME
// on Unix, USERPROFILE on Windows. A variable so tests stand in for a
// platform other than the one they run on.
var userHomeDir = os.UserHomeDir

// baseCacheRoot returns the root directory for prompt cache data. With no
// resolvable home the cache lives under the temp dir: the cache is disposable
// state and its constructors have no error path, so a session without a home
// still runs, with a cache that does not outlive the temp dir.
func baseCacheRoot() string {
	if configHome := os.Getenv("CLAUDE_CONFIG_HOME"); configHome != "" {
		return filepath.Join(configHome, "cache", "prompt-cache")
	}
	if home, err := userHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".claude", "cache", "prompt-cache")
	}
	return filepath.Join(os.TempDir(), "claude-prompt-cache")
}

// SanitizePathSegment replaces non-alphanumeric characters with hyphens and
// caps the length at maxSanitizedLength, appending a hash suffix if needed.
func SanitizePathSegment(value string) string {
	runes := []rune(value)
	sanitized := make([]rune, len(runes))
	for i, ch := range runes {
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') {
			sanitized[i] = ch
		} else {
			sanitized[i] = '-'
		}
	}
	result := string(sanitized)
	if len(result) <= maxSanitizedLength {
		return result
	}
	suffix := fmt.Sprintf("-%x", StableHashBytes([]byte(value)))
	prefixLen := maxSanitizedLength - len(suffix)
	if prefixLen < 0 {
		prefixLen = 0
	}
	return result[:prefixLen] + suffix
}
