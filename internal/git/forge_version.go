package git

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// forgeMetaCacheTTL is how long a cached forge server version stays fresh.
const forgeMetaCacheTTL = 10 * time.Minute

// forgeVersion is a forge server's major.minor release number.
type forgeVersion struct{ major, minor int }

func (v forgeVersion) String() string { return fmt.Sprintf("%d.%d", v.major, v.minor) }

// atLeast reports whether v is release o or later.
func (v forgeVersion) atLeast(o forgeVersion) bool {
	return v.major > o.major || (v.major == o.major && v.minor >= o.minor)
}

// parseForgeVersion parses a major.minor[.patch][suffix] release string
// ("17.9.2-ee", "18.0.0-pre", "3.20.1").
func parseForgeVersion(forgeName, s string) (forgeVersion, error) {
	parts := strings.SplitN(strings.TrimSpace(s), ".", 3)
	if len(parts) < 2 {
		return forgeVersion{}, fmt.Errorf("%s answered version %q, not major.minor", forgeName, s)
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(strings.TrimRightFunc(parts[1], func(r rune) bool { return r < '0' || r > '9' }))
	if err1 != nil || err2 != nil || major <= 0 || minor < 0 {
		return forgeVersion{}, fmt.Errorf("%s answered version %q, not major.minor", forgeName, s)
	}
	return forgeVersion{major, minor}, nil
}
