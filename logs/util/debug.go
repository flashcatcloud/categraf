package util

import (
	keyset "flashcat.cloud/categraf/set/key"
	"strings"

	coreconfig "flashcat.cloud/categraf/config"
)

func Debug() bool {
	if coreconfig.Config.Load().DebugMode && strings.Contains(coreconfig.Config.Load().InputFilters, keyset.LogsAgent) {
		return true
	}
	return false
}
