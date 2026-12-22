//go:build !linux && !darwin

package mcpserver

import (
	"context"
	"sync"
)

var pairFileMu sync.Mutex

func lockPairFile(context.Context, string) (func(), error) {
	pairFileMu.Lock()
	return pairFileMu.Unlock, nil
}
