package box

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

const maxLabel = 63 // longest DNS label

// Slug turns a branch name into the environment name, which is also the
// host name label: "feature/Login" becomes "feature-login".
func Slug(branch string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(branch) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			dash = false
			b.WriteRune(r)
		} else {
			dash = true
		}
	}
	s := b.String()
	sum := sha256.Sum256([]byte(branch))
	hash := hex.EncodeToString(sum[:])[:8]
	if s == "" {
		return "branch-" + hash
	}
	if len(s) > maxLabel {
		s = strings.TrimRight(s[:maxLabel-9], "-") + "-" + hash
	}
	return s
}
