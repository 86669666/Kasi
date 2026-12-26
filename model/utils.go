package model

import (
	"context"
	"errors"
	"maps"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"

	"github.com/bytedance/gopkg/util/gopool"
	"golang.org/x/sync/semaphore"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	BatchUpdateTypeUserQuota = iota
	BatchUpdateTypeTokenQuota
	BatchUpdateTypeUsedQuota
	BatchUpdateTypeChannelUsedQuota
	BatchUpdateTypeRequestCount
	BatchUpdateTypeCount
)

// BatchUpdateReceipt records only the last committed batch of a process-local
// writer. It does not persist queued deltas or recover them after a crash.
// Old writer rows are retained: deleting a live writer's receipt could replay an
// uncertain commit. Storage grows by one row per process that writes a batch.
type BatchUpdateReceipt struct {
	ID        string `gorm:"primaryKey;size:64"`
	BatchID   string `gorm:"not null;size:64"`
	UpdatedAt int64  `gorm:"type:bigint;index"`
}

type batchStores [BatchUpdateTypeCount]map[int]int

var (
	// Only the writer holds the semaphore during SQL. The mutex protects the
	// short handoff between the live maps and the immutable pending snapshot.
	batchUpdateFlushLock = semaphore.NewWeighted(1)
	batchUpdateReceiptID = common.GetUUID()
	batchUpdateMu        sync.Mutex
	batchUpdateStores    = new(batchStores)
	pendingBatchStores   batchStores
	pendingBatchID       string
)

func InitBatchUpdater(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	interval := max(time.Second, time.Duration(common.BatchUpdateInterval)*time.Second)
	gopool.Go(func() {
		defer close(done)
		timer := time.NewTimer(interval)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				if err := batchUpdateContext(ctx); err != nil && ctx.Err() == nil {
					common.SysError(common.LogText("batch update failed, retaining deltas for retry: %v", err))
				}
				timer.Reset(interval)
			}
		}
	})
	return done
}

// FlushBatchUpdate resolves a retained snapshot before draining newer deltas.
// No in-memory queue can recover uncommitted work after a process crash.
func FlushBatchUpdate(ctx context.Context) error {
	backoff := 200 * time.Millisecond
	for {
		wrote, err := writeAccountingBatch(ctx)
		if err == nil {
			if !wrote {
				return nil
			}
			backoff = 200 * time.Millisecond
			continue
		}
		if ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		common.SysError(common.LogText("batch update failed, retaining deltas for retry: %v", err))
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return errors.Join(err, ctx.Err())
		case <-timer.C:
		}
		backoff = min(time.Second, 2*backoff)
	}
}

func addNewRecord(type_, id, value int) {
	batchUpdateMu.Lock()
	defer batchUpdateMu.Unlock()
	addRecordLocked(type_, id, value)
}

func addRecordLocked(type_, id, value int) {
	if batchUpdateStores[type_] == nil {
		batchUpdateStores[type_] = make(map[int]int)
	}
	store := batchUpdateStores[type_]
	store[id] = sumBatchDelta(type_, id, store[id], value)
}

func sumBatchDelta(type_, id, old, value int) int {
	sum := old + value
	if (value > 0 && sum < old) || (value < 0 && sum > old) {
		common.SysError(common.LogText("batch update overflow: type=%d id=%d old=%d value=%d", type_, id, old, value))
		if value > 0 {
			return math.MaxInt
		}
		return math.MinInt
	}
	return sum
}

func pendingBatchUpdateDelta(type_, id int) int {
	if !common.BatchUpdateEnabled {
		return 0
	}
	batchUpdateMu.Lock()
	defer batchUpdateMu.Unlock()
	return sumBatchDelta(type_, id, batchUpdateStores[type_][id], pendingBatchStores[type_][id])
}

func batchUpdate() error {
	return batchUpdateContext(context.Background())
}

func batchUpdateContext(ctx context.Context) error {
	_, err := writeAccountingBatch(ctx)
	return err
}

// A writer may not advance its receipt until the previous commit is confirmed.
func writeAccountingBatch(ctx context.Context) (bool, error) {
	if err := batchUpdateFlushLock.Acquire(ctx, 1); err != nil {
		return false, err
	}
	defer batchUpdateFlushLock.Release(1)

	batchUpdateMu.Lock()
	if pendingBatchID == "" {
		// Legacy financial deltas require explicit reconciliation. Never
		// replay them against the synchronous wallet or token ledger.
		if len(batchUpdateStores[BatchUpdateTypeUserQuota])+len(batchUpdateStores[BatchUpdateTypeTokenQuota]) > 0 {
			common.SysError("pending legacy financial batch requires reconciliation")
		}
		for i := BatchUpdateTypeUsedQuota; i < BatchUpdateTypeCount; i++ {
			if len(batchUpdateStores[i]) > 0 {
				if pendingBatchID == "" {
					pendingBatchID = common.GetUUID()
				}
				pendingBatchStores[i], batchUpdateStores[i] = batchUpdateStores[i], nil
			}
		}
	}
	batchID, stores := pendingBatchID, pendingBatchStores
	batchUpdateMu.Unlock()
	if batchID == "" {
		return false, nil
	}

	common.SysLog(common.LogText("batch update started"))
	var rowErr error
	for {
		var failedID int
		var failedTypes []int
		err := applyAccountingBatch(DB.WithContext(ctx), batchUpdateReceiptID, batchID, func(tx *gorm.DB) error {
			// All writers use the same table and ID order. Other business transactions
			// may still deadlock, in which case this transaction is rolled back.
			for _, id := range slices.Sorted(maps.Keys(stores[BatchUpdateTypeChannelUsedQuota])) {
				if err := updateChannelUsedQuota(tx, id, stores[BatchUpdateTypeChannelUsedQuota][id]); err != nil {
					failedID, failedTypes = id, []int{BatchUpdateTypeChannelUsedQuota}
					return err
				}
			}
			usedQuotaStore := stores[BatchUpdateTypeUsedQuota]
			requestCountStore := stores[BatchUpdateTypeRequestCount]
			userIDs := make(map[int]struct{}, len(usedQuotaStore)+len(requestCountStore))
			for id := range usedQuotaStore {
				userIDs[id] = struct{}{}
			}
			for id := range requestCountStore {
				userIDs[id] = struct{}{}
			}
			for _, id := range slices.Sorted(maps.Keys(userIDs)) {
				if err := addUserStats(tx, id, usedQuotaStore[id], requestCountStore[id]); err != nil {
					failedID, failedTypes = id, []int{BatchUpdateTypeUsedQuota, BatchUpdateTypeRequestCount}
					return err
				}
			}
			return nil
		})
		if err == nil {
			batchUpdateMu.Lock()
			pendingBatchStores, pendingBatchID = batchStores{}, ""
			batchUpdateMu.Unlock()
			common.SysLog(common.LogText("batch update finished"))
			return true, rowErr
		}

		// Only a failed row statement inside the callback proves that this
		// transaction did not commit. On an uncertain commit keep the exact
		// snapshot and ID so the next attempt can check the receipt.
		if len(failedTypes) == 0 || ctx.Err() != nil {
			return false, errors.Join(rowErr, err)
		}
		rowErr = errors.Join(rowErr, err)
		// Requeue the failed row for a later pass, keeping a user's quota
		// and count together. Newer concurrent deltas stay in the live queue.
		batchUpdateMu.Lock()
		for _, kind := range failedTypes {
			if delta, ok := stores[kind][failedID]; ok {
				addRecordLocked(kind, failedID, delta)
				delete(stores[kind], failedID)
			}
		}
		if len(stores[BatchUpdateTypeUsedQuota])+len(stores[BatchUpdateTypeRequestCount])+len(stores[BatchUpdateTypeChannelUsedQuota]) == 0 {
			pendingBatchStores, pendingBatchID = batchStores{}, ""
			batchUpdateMu.Unlock()
			return false, rowErr
		}
		batchID = common.GetUUID()
		pendingBatchID = batchID
		batchUpdateMu.Unlock()
	}
}

// applyAccountingBatch commits SQL increments and their receipt atomically.
// Each serialized writer retains its batch ID until the outcome is resolved.
func applyAccountingBatch(db *gorm.DB, writerID, batchID string, apply func(*gorm.DB) error) error {
	return db.Transaction(func(tx *gorm.DB) error {
		// The old server-side COMMIT may still be finishing after the client sees
		// an error. Claim the writer first: its unique key waits even on a first
		// batch, and on SQLite acquires the write lock before any snapshot read.
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&BatchUpdateReceipt{ID: writerID, BatchID: ""}).Error; err != nil {
			return err
		}
		var receipt BatchUpdateReceipt
		// MySQL REPEATABLE READ needs a current read after waiting for the commit.
		if err := lockForUpdate(tx).Where("id = ?", writerID).Take(&receipt).Error; err != nil {
			return err
		}
		if receipt.BatchID == batchID {
			return nil
		}
		if err := apply(tx); err != nil {
			return err
		}
		return tx.Model(&BatchUpdateReceipt{}).Where("id = ?", writerID).Update("batch_id", batchID).Error
	})
}

func RecordExist(err error) (bool, error) {
	if err == nil {
		return true, nil
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	return false, err
}

func shouldUpdateRedis(fromDB bool, err error) bool {
	return common.RedisEnabled && fromDB && err == nil
}
