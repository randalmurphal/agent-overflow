package boot

import (
	"runtime"

	"agent-overflow/internal/appupdate"
)

// serviceArtifactPlatform is the release-asset token THIS binary is, shared
// with `agent-overflow service update` through appupdate.ServiceArtifactPlatform.
func serviceArtifactPlatform() string {
	return appupdate.ServiceArtifactPlatform(runtime.GOOS)
}
