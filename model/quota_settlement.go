package model

import (
	"errors"
	"fmt"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// A lost COMMIT reply cannot be treated as a rollback or retried as a new debit.
var ErrSettlementCommitUnknown = errors.New("quota settlement commit outcome unknown")
var ErrTokenReservation = errors.New("token reservation failed")

// A nil token denotes a token-free payer (personal OAuth or playground).
type BillingToken struct {
	ID  int
	Key string
}

func billingTransaction(walletID int, token *BillingToken, apply func(*gorm.DB) error) error {
	ready := false
	err := DB.Transaction(func(tx *gorm.DB) error {
		err := apply(tx)
		ready = err == nil
		return err
	})
	if !ready {
		return err
	}
	// SQL owns money. Invalidate projections even when the commit reply was lost.
	if walletID > 0 {
		if cacheErr := invalidateUserCache(walletID); cacheErr != nil {
			common.SysLog(common.LogText("failed to invalidate user quota projection: %s", cacheErr.Error()))
		}
	}
	if token != nil && token.Key != "" {
		_ = invalidateTokenCacheForMutation(token.Key)
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSettlementCommitUnknown, err)
	}
	return nil
}

func (t *BillingToken) reserve(tx *gorm.DB, userID, amount int) error {
	if t == nil || amount == 0 {
		return nil
	}
	ok, err := reserveTokenQuotaSQL(tx.Where("user_id = ?", userID).Session(&gorm.Session{}), t.ID, t.Key, amount)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrTokenReservation, err)
	}
	if !ok {
		return errors.Join(ErrTokenReservation, ErrTokenExhausted)
	}
	return nil
}

// Historical tasks store only the token ID. Resolve even soft-deleted rows
// under the same transaction, and never adjust another user's token.
func (t *BillingToken) settle(tx *gorm.DB, userID, delta int) error {
	if t == nil || delta == 0 {
		return nil
	}
	if t.ID <= 0 {
		return gorm.ErrRecordNotFound
	}
	if t.Key == "" {
		var token Token
		if err := lockForUpdate(tx.Unscoped()).Select(commonKeyCol).Where("id = ? AND user_id = ?", t.ID, userID).First(&token).Error; err != nil {
			return err
		}
		t.Key = token.Key
	}
	return changeTokenQuotaSQL(tx.Where("user_id = ? AND "+commonKeyCol+" = ?", userID, t.Key), t.ID, -delta)
}

// SettleWalletQuota allows arrears on completed requests, unlike admission.
func SettleWalletQuota(userID, delta int, token *BillingToken) error {
	if delta == 0 {
		return nil
	}
	if delta < -common.MaxWalletQuota || delta > common.MaxWalletQuota {
		return ErrWalletQuotaLimitExceeded
	}
	return billingTransaction(userID, token, func(tx *gorm.DB) error {
		return applyWalletSettlement(tx, userID, delta, token)
	})
}

func applyWalletSettlement(tx *gorm.DB, userID, delta int, token *BillingToken) error {
	var err error
	if delta > 0 {
		err = decreaseUserQuota(tx, userID, delta)
	} else {
		err = increaseUserQuota(tx, userID, -delta)
	}
	if err != nil {
		return err
	}
	return token.settle(tx, userID, delta)
}

// SettleMidjourneyQuota commits the refund marker with both balances. A
// stale poll cannot consume a marker that has already been refunded.
func SettleMidjourneyQuota(task *Midjourney, token *BillingToken, refund bool) error {
	if task.Quota < 0 || task.Quota > common.MaxWalletQuota {
		return ErrWalletQuotaLimitExceeded
	}
	if task.Quota == 0 {
		return nil
	}
	return billingTransaction(task.UserId, token, func(tx *gorm.DB) error {
		delta := task.Quota
		if refund {
			delta = -delta
		}
		if err := applyWalletSettlement(tx, task.UserId, delta, token); err != nil {
			return err
		}
		row := tx.Model(&Midjourney{}).Where("id = ? AND user_id = ?", task.Id, task.UserId)
		var result *gorm.DB
		if refund {
			result = row.Where("quota = ? AND COALESCE(token_id, 0) = ?", task.Quota, task.TokenId).Update("quota", 0)
		} else {
			tokenID := 0
			if token != nil {
				tokenID = token.ID
			}
			result = row.Where("quota = 0 AND billing_channel_id = 0 AND status <> ?", "FAILURE").Updates(map[string]any{"quota": task.Quota, "token_id": tokenID, "billing_channel_id": task.BillingChannelId})
		}
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrTaskObligationConflict
		}
		return nil
	})
}
