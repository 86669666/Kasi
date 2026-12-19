package model

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// An entitlement is never reset or reused. Older periods remain addressable
// for callbacks, evidence-based reconciliation and refunds after renewal.
type OrganizationSubscription struct {
	ID             int64  `gorm:"primaryKey" json:"id,string"`
	OrganizationID int64  `gorm:"not null;uniqueIndex:uq_org_subscription_request,priority:1" json:"-"`
	RequestID      string `gorm:"size:36;not null;uniqueIndex:uq_org_subscription_request,priority:2" json:"-"`
	Total          int64  `gorm:"not null" json:"total,string"`
	Used           int64  `gorm:"not null" json:"used,string"`
	Held           int64  `gorm:"not null" json:"held,string"`
	StartsAt       int64  `gorm:"not null" json:"starts_at"`
	EndsAt         int64  `gorm:"not null" json:"ends_at"`
	WalletOverflow bool   `gorm:"not null" json:"wallet_overflow"`
}

func (p OrganizationSubscription) valid() bool {
	return p.ID > 0 && p.StartsAt > 0 && p.EndsAt > p.StartsAt && p.Total > 0 && p.Total <= common.MaxWalletQuota && p.Used >= 0 && p.Used <= p.Total && p.Held >= 0 && p.Held <= p.Total-p.Used
}

func latestOrganizationSubscription(tx *gorm.DB, org int64) (OrganizationSubscription, error) {
	var p OrganizationSubscription
	err := lockForUpdate(tx).Where("organization_id = ?", org).Order("id desc").Limit(1).Find(&p).Error
	if err == nil && p.ID != 0 && !p.valid() {
		return p, ErrOrganizationConflict
	}
	return p, err
}

func (s *organizationState) activateSubscription(c OrganizationCommand) error {
	key, err := uuid.Parse(c.WalletRequestID)
	if err != nil || key == uuid.Nil || key.String() != c.WalletRequestID || c.SubscriptionDays < 1 || c.SubscriptionDays > 366 || c.WalletAmount <= 0 || c.WalletAmount > common.MaxWalletQuota || (c.Billing.Decision != "only" && c.Billing.Decision != "wallet") || c.Billing != (OrganizationBillingTerms{Decision: c.Billing.Decision}) {
		return ErrOrganizationInvalidInput
	}
	if err = s.requireEnabled(); err != nil {
		return err
	}
	w, err := lockOrganizationChargeWallet(s.tx, s.org.ID)
	if err != nil {
		return err
	}
	prev, err := latestOrganizationSubscription(s.tx, s.org.ID)
	if err != nil {
		return err
	}
	var duplicate OrganizationSubscription
	if err = lockForUpdate(s.tx).Where("organization_id = ? AND request_id = ?", s.org.ID, c.WalletRequestID).Find(&duplicate).Error; err != nil {
		return err
	}
	policy, err := s.terms(0)
	if err != nil {
		return err
	}
	s.now = organizationNow().Unix()
	if policy.Monthly <= 0 || prev.EndsAt > s.now || duplicate.ID != 0 {
		return ErrOrganizationConflict
	}
	if _, err = validateOrganizationIdentity(s.tx, s.identity, s.now); err != nil {
		return err
	}
	if err = s.authorize("subscription", c, s.binding(c)); err != nil {
		return err
	}
	if err = s.advance(c); err != nil {
		return err
	}
	if w.ID == 0 {
		if err = s.tx.Create(&OrganizationWallet{OrganizationID: s.org.ID, CreatedAt: s.now, UpdatedAt: s.now}).Error; err != nil {
			return err
		}
	}
	p := OrganizationSubscription{OrganizationID: s.org.ID, RequestID: c.WalletRequestID, Total: c.WalletAmount, StartsAt: s.now, EndsAt: s.now + c.SubscriptionDays*86400, WalletOverflow: c.Billing.Decision == "wallet"}
	if err = s.tx.Create(&p).Error; err != nil {
		return err
	}
	return s.event("organization.subscription", 0, "billing", p.ID, 0, "", c.Billing.Decision, "subscription", "", p.EndsAt)
}

// All funding mutations run inside the organization and wallet locks.
// The wallet leg is always the remainder, including for pre-upgrade charges.
func reserveSubscription(tx *gorm.DB, c *OrganizationCharge) error {
	p, err := latestOrganizationSubscription(tx, c.OrganizationID)
	if err != nil || p.ID == 0 {
		return err
	}
	now := organizationNow().Unix()
	if now < p.StartsAt {
		return ErrOrganizationConflict
	}
	if now < p.EndsAt {
		c.SubscriptionReserved = min(c.Reserved, p.Total-p.Used-p.Held)
	}
	if c.SubscriptionReserved < c.Reserved && !p.WalletOverflow {
		return ErrOrganizationChargeFunds
	}
	if c.SubscriptionReserved == 0 {
		return nil
	}
	c.SubscriptionID = p.ID
	return organizationCAS(tx.Model(&p).Where("held = ? AND used = ?", p.Held, p.Used).Update("held", p.Held+c.SubscriptionReserved))
}

func (c OrganizationCharge) fundingValid() bool {
	return c.SubscriptionReserved >= 0 && c.SubscriptionReserved <= c.Reserved && (c.SubscriptionID == 0 && c.SubscriptionReserved == 0 || c.SubscriptionID > 0 && c.SubscriptionReserved > 0)
}

func (c OrganizationCharge) subscription(tx *gorm.DB) (OrganizationSubscription, error) {
	var p OrganizationSubscription
	err := lockForUpdate(tx).Where("organization_id = ? AND id = ?", c.OrganizationID, c.SubscriptionID).First(&p).Error
	if err == nil && !p.valid() {
		err = ErrOrganizationConflict
	}
	return p, err
}

func (c OrganizationCharge) transitionSubscription(tx *gorm.DB, to string, actual int64) error {
	p, err := c.subscription(tx)
	if err != nil {
		return err
	}
	used, held := p.Used, p.Held
	switch to {
	case OrganizationChargeSettled, OrganizationChargeReleased:
		held -= c.SubscriptionReserved
		if to == OrganizationChargeSettled {
			used += min(actual, c.SubscriptionReserved)
		}
	case OrganizationChargeRefunded:
		used -= min(c.Actual, c.SubscriptionReserved)
	default:
		return ErrOrganizationConflict
	}
	if held < 0 || used < 0 || used > p.Total-held {
		return ErrOrganizationConflict
	}
	// A zero-cost reversal only changes the charge state. MySQL reports
	// zero affected rows for a no-op update of the period.
	if held == p.Held && used == p.Used {
		return nil
	}
	return organizationCAS(tx.Model(&p).Where("held = ? AND used = ?", p.Held, p.Used).Updates(map[string]any{"held": held, "used": used}))
}
