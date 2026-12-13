package service

import (
	"context"
	"errors"
	"os"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
)

var errCleanupWorker = errors.New("invalid OAuth cleanup worker configuration")

func cleanupWorkerEnabled(value string, master bool, bridge *OAuthProviderBridge, ready bool) (bool, error) {
	if value == "" {
		return false, nil
	}
	enabled, err := strconv.ParseBool(value)
	if err != nil || enabled && (master || !ready || !bridge.RevocationEnabled() || bridge.resource == nil) {
		return false, errCleanupWorker
	}
	return enabled, nil
}

// StartOAuthCleanupWorker is for a designated non-master with a writable
// grant store and no master scheduler. Never start the general task runner here.
func StartOAuthCleanupWorker(ctx context.Context) (func(), error) {
	enabled, err := cleanupWorkerEnabled(os.Getenv("OAUTH_CLEANUP_WORKER_ENABLED"), common.IsMasterNode, CurrentOAuthProviderBridge(), model.OAuthCleanupReady())
	if err != nil || !enabled {
		return nil, err
	}
	owner := common.GetUUID()
	done := make(chan struct{})
	go func() {
		defer close(done)
		runCleanupLoop(ctx, OAuthCleanupHandler{}.Interval(), func() {
			bridge := CurrentOAuthProviderBridge()
			if !bridge.RevocationEnabled() || bridge.resource == nil || !model.OAuthCleanupReady() {
				common.SysError(common.LogText("OAuth cleanup worker unavailable"))
				return
			}
			if _, err := RunOAuthCleanup(ctx, bridge, owner); err != nil && ctx.Err() == nil {
				common.SysError(common.LogText("OAuth cleanup worker round failed"))
			}
		})
	}()
	return func() { <-done }, nil
}

func runCleanupLoop(ctx context.Context, interval time.Duration, run func()) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		run()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
