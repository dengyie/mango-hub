package metricstore

import (
	"context"
	"fmt"
)

// CheckStoreIntegrity runs the metric store's SQLite quick_check and returns
// its problem lines (empty when healthy or when the store is not SQLite).
func CheckStoreIntegrity(ctx context.Context) ([]string, error) {
	if err := storeOperations.AcquireShared(ctx); err != nil {
		return nil, fmt.Errorf("wait for metric store operation before integrity check: %w", err)
	}
	defer storeOperations.ReleaseShared()

	storeMu.RLock()
	defer storeMu.RUnlock()
	activeStore := store
	if activeStore == nil {
		return nil, fmt.Errorf("metric store not initialized")
	}
	return activeStore.QuickCheck(ctx)
}
