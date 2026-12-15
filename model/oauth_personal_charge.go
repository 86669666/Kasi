package model

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

const (
	personalReserved      = "reserved"
	personalMetered       = "metered"
	personalRefundPending = "refund_pending"
	personalRefunded      = "refunded"
	personalSettled       = "settled"
)

var ErrPersonalChargeConflict = errors.New("personal charge state or identity conflict")

// PersonalInferenceCharge is the primary database receipt for one fixed fee.
// Ref is derived from the server request ID, never a caller-supplied key.
type PersonalInferenceCharge struct {
	// Token quotes carry no message text, request headers or credentials.
	Metering      string `gorm:"type:text"`
	Result        string `gorm:"type:text"`
	Ref           string `gorm:"type:char(64);primaryKey;index:idx_personal_refund_due,priority:3"`
	UserID        int    `gorm:"not null;index"`
	Amount        int    `gorm:"not null"`
	GrantRef      string `gorm:"type:char(64);not null"`
	GrantRevision int64  `gorm:"not null"`
	UserGroup     string `gorm:"type:text;not null"`
	ModelName     string `gorm:"type:text;not null"`
	ChannelID     int    `gorm:"not null"`
	State         string `gorm:"type:varchar(16);not null;index:idx_personal_refund_due,priority:1"`
	RetryAt       int64  `gorm:"not null;index:idx_personal_refund_due,priority:2"`
	Version       int64  `gorm:"not null"`
	CreatedAt     int64
	UpdatedAt     int64
}

func PersonalInferenceRef(requestID string) string {
	if requestID == "" {
		return ""
	}
	h := sha256.Sum256([]byte(requestID))
	return hex.EncodeToString(h[:])
}

// The caller must hold the payer lock inside the grant admission transaction.
// An insert conflict rolls back the debit, even if the earlier request settled.
func reservePersonalCharge(tx *gorm.DB, u *User, charge PersonalInferenceCharge) (bool, error) {
	if charge.UserID != u.Id || u.Id <= 0 || charge.Amount <= 0 || charge.Amount > common.MaxQuota ||
		len(charge.Ref) != 64 || len(charge.GrantRef) != 64 || charge.GrantRevision <= 0 || charge.ChannelID <= 0 ||
		charge.UserGroup != u.Group || charge.ModelName == "" {
		return false, ErrPersonalChargeConflict
	}
	ok, err := reserveLockedWallet(tx, u, charge.Amount, false)
	if err != nil || !ok {
		return false, err
	}
	charge.State, charge.Version, charge.RetryAt = personalReserved, 1, time.Now().Add(time.Hour).Unix()
	if charge.Metering != "" {
		charge.State = personalMetered
	}
	if err := tx.Create(&charge).Error; err != nil {
		return false, err
	}
	return true, nil
}

// Refund intent must survive failure of the separate credit transaction.
// A repeated intent after a successful refund is also a no-op.
func (c PersonalInferenceCharge) RequestRefund(ctx context.Context) error {
	_, err := c.transition(ctx, personalRefundPending)
	return err
}

func (c PersonalInferenceCharge) Refund(ctx context.Context) (bool, error) {
	return c.transition(ctx, personalRefunded)
}

func (c PersonalInferenceCharge) Settle(ctx context.Context) (bool, error) {
	return c.transition(ctx, personalSettled)
}

// Lock the payer before the receipt on every path. Revocation cannot change
// the owner of a historical debit. Only the first committed transition wins.
func (c PersonalInferenceCharge) transition(ctx context.Context, target string) (bool, error) {
	return c.transitionWithLog(ctx, target, nil)
}
func (c PersonalInferenceCharge) transitionWithLog(ctx context.Context, target string, usage *ManagedUsage) (bool, error) {
	changed := false
	credit := 0
	var token *Token
	active, pending := personalMetered, personalRefundPending
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := LockOAuthUser(tx, c.UserID); err != nil {
			return err
		}
		var payer User
		if err := tx.Select("id").First(&payer, c.UserID).Error; err != nil {
			return err
		}
		var f *ManualFunding
		if c.Metering != "" && c.noGrant() {
			var err error
			f, err = c.funding()
			if err != nil || f == nil {
				return ErrPersonalChargeConflict
			}
			active, pending = keyMetered, keyRefundPending
			if target == personalRefundPending {
				target = pending
			} else {
				token, err = f.original(tx, c.UserID)
				if err != nil {
					return err
				}
			}
		}
		var row PersonalInferenceCharge
		if err := lockForUpdate(tx).Where("ref = ?", c.Ref).Take(&row).Error; err != nil {
			return err
		}
		if row.Ref != c.Ref || row.UserID != payer.Id || row.Amount != c.Amount || row.Amount <= 0 || row.Amount > common.MaxQuota {
			return ErrPersonalChargeConflict
		}
		if (row.State == keyMetered || row.State == keyRefundPending) && (f == nil || !row.sameAttempt(c)) {
			return ErrPersonalChargeConflict
		}
		if f != nil && (!row.noGrant() || !row.sameAttempt(c)) {
			return ErrPersonalChargeConflict
		}
		if row.Metering != "" && (usage != nil || target == pending) {
			if !row.sameAttempt(c) {
				return ErrPersonalChargeConflict
			}
			if row.State == active && row.Version != max(c.Version, 1) {
				return ErrPersonalChargeConflict
			}
		}
		if usage != nil {
			if target != personalSettled || LOG_DB != DB || row.Metering == "" {
				return ErrPersonalChargeConflict
			}
			result, err := common.Marshal(usage)
			if err != nil {
				return err
			}
			if row.State == personalSettled {
				if row.Result != string(result) {
					return ErrPersonalChargeConflict
				}
				return nil
			}
			if row.State != active || row.Result != "" {
				return ErrPersonalChargeConflict
			}
			if token != nil {
				if err := returnKeyQuota(tx, token, row.Amount-usage.Quota); err != nil {
					return err
				}
			}
			if err := row.settleMetered(tx, *usage, string(result), token, f); err != nil {
				return err
			}
			credit = row.Amount - usage.Quota
			changed = true
			return nil
		}
		if row.Metering != "" && target == personalSettled {
			return ErrPersonalChargeConflict
		}
		if row.State == target || (target == pending && row.State == personalRefunded) {
			return nil
		}
		from := personalReserved
		retryAt := int64(0)
		switch target {
		case pending:
			if row.Metering != "" {
				if row.Metering != c.Metering {
					return ErrPersonalChargeConflict
				}
				from = active
			}
			retryAt = time.Now().Unix()
		case personalRefunded:
			from = pending
		case personalSettled:
		default:
			return ErrPersonalChargeConflict
		}
		if row.State != from {
			return ErrPersonalChargeConflict
		}
		if token != nil && target == personalRefunded {
			if err := returnKeyQuota(tx, token, row.Amount); err != nil {
				return err
			}
		}
		if err := row.applyOutcome(tx, target, retryAt); err != nil {
			return err
		}
		changed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if changed && token != nil {
		_ = invalidateTokenCacheForMutation(token.Key)
		_ = invalidateUserCache(c.UserID)
		return true, nil
	}
	if changed && credit > 0 {
		syncCreditUserQuotaCache(c.UserID, credit, "personal inference")
	}
	if changed && target == personalRefunded {
		syncCreditUserQuotaCache(c.UserID, c.Amount, "personal inference")
	}
	return changed, nil
}

// Caller holds the same payer lock as admission, settlement and refund.
// Missing or unreadable ledgers must not silently allow account ID reuse.
func guardPersonalChargeDeletion(tx *gorm.DB, id int) error {
	var rows []PersonalInferenceCharge
	if err := lockForUpdate(tx).Select("ref").Where("user_id = ? AND (state IS NULL OR state NOT IN ?)", id, []string{personalRefunded, personalSettled}).Limit(1).Find(&rows).Error; err != nil {
		return err
	}
	if len(rows) != 0 {
		return ErrPersonalChargeConflict
	}
	return nil
}

// A reserved fee is not evidence that delivery failed. Its deadline only
// schedules an operator warning. Never infer a refund from elapsed time.
func duePersonalCharges(ctx context.Context, now int64) *gorm.DB {
	return DB.WithContext(ctx).Model(&PersonalInferenceCharge{}).
		Where("state IN ? AND retry_at <= ?", []string{personalRefundPending, personalReserved, personalMetered, keyRefundPending, keyMetered}, now).
		Where("state IN ? OR created_at <= ?", []string{personalRefundPending, keyRefundPending}, now-3600)
}

func PersonalChargeRecoveryDue(ctx context.Context) (bool, error) {
	var refs []string
	err := duePersonalCharges(ctx, time.Now().Unix()).Limit(1).Pluck("ref", &refs).Error
	return len(refs) > 0, err
}

type PersonalRecoveryResult struct {
	Refunded   int `json:"refunded"`
	Deferred   int `json:"deferred"`
	Unresolved int `json:"unresolved"`
}

// PersonalRecoveryScan keeps only a fairness cursor. Losing it restarts the
// scan without changing any payment decision. Freeze the due cutoff per sweep.
type PersonalRecoveryScan struct {
	mu     sync.Mutex
	cutoff int64
	at     int64
	ref    string
}

// Run processes only explicitly requested refunds.
// Advancing the next check before processing keeps a failed payer from
// starving later receipts. Crashes leave a bounded delay, never a lost claim.
func (scan *PersonalRecoveryScan) Run(ctx context.Context) (PersonalRecoveryResult, error) {
	var result PersonalRecoveryResult
	scan.mu.Lock()
	defer scan.mu.Unlock()
	const batch = 20
	now := time.Now()
	if scan.ref == "" {
		scan.cutoff = now.Unix()
	}
	var rows []PersonalInferenceCharge
	q := duePersonalCharges(ctx, scan.cutoff)
	if scan.ref != "" {
		q = q.Where("(retry_at > ? OR (retry_at = ? AND ref > ?))", scan.at, scan.at, scan.ref)
	}
	if err := q.Select("ref", "user_id", "amount", "state", "version", "retry_at").Order("retry_at, ref").Limit(batch).Find(&rows).Error; err != nil {
		return result, err
	}
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		delay := time.Minute
		if row.State == personalReserved || row.State == personalMetered || row.State == keyMetered {
			delay = time.Hour
		}
		// This standalone compare-and-set owns no lock when Refund acquires the
		// payer lock. A concurrent settlement or refund invalidates this scan.
		scan.at, scan.ref = row.RetryAt, row.Ref
		claimCtx, cancel := context.WithTimeout(ctx, time.Second)
		claim := DB.WithContext(claimCtx).Model(&PersonalInferenceCharge{}).
			Where("ref = ? AND state = ? AND version = ? AND retry_at <= ?", row.Ref, row.State, row.Version, now.Unix()).
			UpdateColumn("retry_at", now.Add(delay).Unix())
		cancel()
		if claim.Error != nil {
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			result.Deferred++
			common.SysError(common.LogText("OAuth wallet recovery claim failed for receipt %s", row.Ref))
			continue
		}
		if claim.RowsAffected == 0 {
			continue
		}
		if row.State == personalReserved || row.State == personalMetered || row.State == keyMetered {
			result.Unresolved++
			common.SysError(common.LogText("OAuth wallet reservation needs reconciliation for receipt %s", row.Ref))
			continue
		}
		if row.State == keyRefundPending {
			var current PersonalInferenceCharge
			if err := DB.WithContext(ctx).Where("ref = ? AND state = ? AND version = ?", row.Ref, keyRefundPending, row.Version).Take(&current).Error; err != nil {
				result.Deferred++
				continue
			}
			row = current
		}
		refundCtx, stop := context.WithTimeout(ctx, 2*time.Second)
		changed, err := row.Refund(refundCtx)
		stop()
		if err != nil {
			result.Deferred++
			common.SysError(common.LogText("OAuth wallet refund unconfirmed for receipt %s", row.Ref))
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			continue
		}
		if changed {
			result.Refunded++
		}
	}
	if len(rows) < batch {
		scan.ref = ""
	}
	return result, ctx.Err()
}

// Caller holds the original payer and receipt locks and has verified the
// transition. Wallet and receipt must commit or roll back together.
func (row PersonalInferenceCharge) applyOutcome(tx *gorm.DB, target string, retryAt int64) error {
	if target == personalSettled {
		usage := tx.Model(&User{}).Where("id = ?", row.UserID).UpdateColumns(map[string]any{
			"used_quota":    gorm.Expr("used_quota + ?", row.Amount),
			"request_count": gorm.Expr("request_count + 1"),
		})
		if usage.Error != nil {
			return usage.Error
		}
		if usage.RowsAffected != 1 {
			return gorm.ErrRecordNotFound
		}
	}
	if target == personalRefunded {
		credit := tx.Model(&User{}).Where("id = ? AND quota <= ?", row.UserID, common.MaxWalletQuota-row.Amount).UpdateColumn("quota", gorm.Expr("quota + ?", row.Amount))
		if credit.Error != nil {
			return credit.Error
		}
		if credit.RowsAffected != 1 {
			return ErrWalletQuotaLimitExceeded
		}
	}
	update := tx.Model(&PersonalInferenceCharge{}).Where("ref = ? AND state = ? AND version = ?", row.Ref, row.State, row.Version).Updates(map[string]any{"state": target, "version": row.Version + 1, "retry_at": retryAt})
	if update.Error != nil {
		return update.Error
	}
	if update.RowsAffected != 1 {
		return ErrPersonalChargeConflict
	}

	return nil
}

func (row PersonalInferenceCharge) sameAttempt(c PersonalInferenceCharge) bool {
	return row.Ref == c.Ref && row.Amount == c.Amount && row.UserID == c.UserID && row.ModelName == c.ModelName && row.ChannelID == c.ChannelID && row.UserGroup == c.UserGroup && (row.GrantRef == c.GrantRef || row.noGrant() && c.noGrant()) && row.GrantRevision == c.GrantRevision && row.Metering == c.Metering
}
