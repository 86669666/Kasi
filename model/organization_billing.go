package model

import (
	"context"
	"regexp"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// Policy rows are immutable. User 0 sets the platform contract for group default.
// Rates are internal quota per million tokens. Monthly zero revokes spending.
type OrganizationBillingTerms struct {
	Monthly    int64  `json:"monthly,string"`
	Daily      int64  `json:"daily,string"`
	Single     int64  `json:"single,string"`
	Model      string `json:"model" gorm:"size:128"`
	ChannelID  int64  `json:"channel_id,string"`
	InputRate  int64  `json:"input_rate,string"`
	OutputRate int64  `json:"output_rate,string"`
	ChargeID   int64  `json:"charge_id,string"`
	Decision   string `json:"decision" gorm:"size:16"`
	Evidence   string `json:"-" gorm:"size:96"`
	Actual     int64  `json:"actual,string"`
}
type OrganizationBillingPolicy struct {
	ID                       int64 `json:"id,string" gorm:"primaryKey"`
	OrganizationID           int64 `json:"-" gorm:"index:idx_org_terms,priority:1"`
	UserID                   int   `json:"user_id,string" gorm:"index:idx_org_terms,priority:2"`
	MemberRevision           int64 `json:"-"`
	Revision                 int64 `json:"revision,string"`
	OrganizationBillingTerms `gorm:"embedded"`
}
type OrganizationChatRecord struct {
	OAuth            bool  `gorm:"not null;default:false"`
	ChargeID         int64 `gorm:"primaryKey;autoIncrement:false"`
	PolicyID         int64
	BudgetID         int64
	Model            string `gorm:"size:128"`
	ChannelID        int64
	Stream           bool
	PromptTokens     int64
	CompletionTokens int64
}

var billingIdentifier = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,95}$")

func mutateOrganizationBilling(i AuthSessionIdentity, c OrganizationCommand, op *organizationExecution) error {
	if err := validateOrganizationCommand(op.action, c); err != nil {
		return err
	}
	return withOrganization(i, c, true, func(s *organizationState) error {
		t := c.Billing
		p := OrganizationBillingPolicy{OrganizationID: s.org.ID, UserID: c.TargetUserID, OrganizationBillingTerms: t}
		if s.org.DissolvedAt != 0 {
			return ErrOrganizationTerminal
		}
		if op.action == "member_budget" {
			if err := s.requireOwner(); err != nil {
				return err
			}
			m := s.member(c.TargetUserID)
			if m == nil || !s.activeUser(c.TargetUserID) {
				return ErrOrganizationNotFound
			}
			p.MemberRevision = m.Revision
		} else if s.users[i.UserID].Role != common.RoleRootUser || c.TargetUserID != 0 {
			return ErrOrganizationForbidden
		}
		if op.action == "subscription" {
			return s.activateSubscription(c)
		}
		var charge OrganizationCharge
		var wallet *OrganizationWallet
		var to string
		switch op.action {
		case "billing_policy", "member_budget":
			if err := s.requireEnabled(); err != nil {
				return err
			}
			if t.Monthly < 0 || t.Monthly > common.MaxWalletQuota || t.Single < 0 || t.Daily < 0 || t.Single > t.Monthly || t.Daily > t.Monthly || t.ChargeID != 0 || t.Actual != 0 || t.Decision != "" || t.Evidence != "" {
				return ErrOrganizationInvalidInput
			}
			if op.action == "billing_policy" {
				if t.Monthly > 0 && (t.Single == 0 || t.Single > 2147483647 || !billingIdentifier.MatchString(t.Model) || t.ChannelID <= 0 || t.ChannelID > 2147483647 || t.InputRate <= 0 || t.OutputRate <= 0 || t.InputRate > common.MaxWalletQuota || t.OutputRate > common.MaxWalletQuota) {
					return ErrOrganizationInvalidInput
				}
				if t.Monthly == 0 && t != (OrganizationBillingTerms{}) {
					return ErrOrganizationInvalidInput
				}
			} else if t.Model != "" || t.ChannelID != 0 || t.InputRate != 0 || t.OutputRate != 0 {
				return ErrOrganizationInvalidInput
			}
		default:
			if t.ChargeID <= 0 || !billingIdentifier.MatchString(t.Evidence) || t != (OrganizationBillingTerms{ChargeID: t.ChargeID, Actual: t.Actual, Decision: t.Decision, Evidence: t.Evidence}) {
				return ErrOrganizationInvalidInput
			}
			var err error
			wallet, err = lockOrganizationChargeWallet(s.tx, s.org.ID)
			if err != nil {
				return err
			}
			if err = lockForUpdate(s.tx).Where("organization_id = ? AND id = ?", s.org.ID, t.ChargeID).Find(&charge).Error; err != nil {
				return err
			}
			if charge.ID == 0 || charge.WalletID != wallet.ID {
				return ErrOrganizationNotFound
			}
			var chat OrganizationChatRecord
			if err = s.tx.Where("charge_id = ?", charge.ID).Find(&chat).Error; err != nil {
				return err
			}
			if chat.ChargeID == 0 {
				return ErrOrganizationForbidden
			}
			switch {
			case op.action == "billing_refund" && charge.State == OrganizationChargeSettled && t.Decision == "refund" && t.Actual == charge.Actual:
				to = OrganizationChargeRefunded
			case op.action == "billing_resolve" && charge.State == OrganizationChargeDispatched && s.now-charge.DispatchedAt >= 900:
				if t.Decision == "release" && t.Actual == 0 {
					to = OrganizationChargeReleased
				}
				if t.Decision == "settle" && t.Actual > 0 && t.Actual <= charge.Reserved {
					to = OrganizationChargeSettled
				}
			}
			if to == "" {
				return ErrOrganizationConflict
			}
		}
		if err := s.authorize(op.action, c, s.binding(c)); err != nil {
			return err
		}
		if err := s.advance(c); err != nil {
			return err
		}
		if to != "" {
			if err := applyOrganizationChargeTransition(s.tx, s.org, wallet, &charge, charge.State, to, t.Actual); err != nil {
				return err
			}
		}
		p.Revision = s.org.Revision
		if err := s.tx.Create(&p).Error; err != nil {
			return err
		}
		return s.event("organization."+op.action, c.TargetUserID, "billing", p.ID, 0, "", to, op.action, "", 0)
	}, op)
}

func (s *organizationState) terms(uid int) (OrganizationBillingPolicy, error) {
	var p OrganizationBillingPolicy
	err := lockForUpdate(s.tx).Where("organization_id = ? AND user_id = ? AND charge_id = 0", s.org.ID, uid).Order("id desc").Limit(1).Find(&p).Error
	if uid != 0 && (s.member(uid) == nil || s.member(uid).Revision != p.MemberRevision) {
		p = OrganizationBillingPolicy{UserID: uid}
	}
	return p, err
}

// The charge ledger is also the budget ledger. Locking reads under the wallet
// lock see concurrent commits even under MySQL repeatable read. Released and
// refunded rows make no contribution, including after rejoining or month rollover.
func (s *organizationState) checkOrganizationBudget(c *OrganizationCharge, chat *OrganizationChatRecord) error {
	p, err := s.terms(0)
	if err != nil {
		return err
	}
	if p.ID == 0 && chat == nil {
		sub, e := latestOrganizationSubscription(s.tx, s.org.ID)
		if e != nil {
			return e
		}
		if sub.ID != 0 {
			return ErrOrganizationForbidden
		}
		return nil
	}
	b, err := s.terms(c.ActorUserID)
	if err != nil {
		return err
	}
	if chat != nil && (p.ID != chat.PolicyID || b.ID != chat.BudgetID || p.Model != chat.Model || p.ChannelID != chat.ChannelID) {
		return ErrOrganizationConflict
	}
	if p.Monthly <= 0 || b.Monthly <= 0 {
		return ErrOrganizationForbidden
	}
	now := organizationNow().UTC()
	if c.ID == 0 {
		c.CreatedAt = now.Unix()
	}
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).Unix()
	day := now.Truncate(24 * time.Hour).Unix()
	var rows []OrganizationCharge
	if err := lockForUpdate(s.tx).Select("state,actor_user_id,reserved,actual,created_at").Where("organization_id = ? AND created_at >= ? AND id <> ? AND state IN ?", s.org.ID, start, c.ID, []string{OrganizationChargeReserved, OrganizationChargeDispatched, OrganizationChargeSettled}).Find(&rows).Error; err != nil {
		return err
	}
	for _, limit := range []OrganizationBillingPolicy{p, b} {
		if limit.Single > 0 && c.Reserved > limit.Single {
			return ErrOrganizationChargeFunds
		}
		monthly, daily := limit.Monthly, limit.Daily
		for _, r := range rows {
			if limit.UserID != 0 && r.ActorUserID != limit.UserID {
				continue
			}
			n := r.Reserved
			if r.State == OrganizationChargeSettled {
				n = r.Actual
			}
			if n < 0 || n > monthly {
				return ErrOrganizationChargeFunds
			}
			monthly -= n
			if limit.Daily > 0 && r.CreatedAt >= day {
				daily -= n
				if daily < 0 {
					return ErrOrganizationChargeFunds
				}
			}
		}
		if monthly < c.Reserved || limit.Daily > 0 && daily < c.Reserved {
			return ErrOrganizationChargeFunds
		}
	}
	return nil
}

func DispatchOrganizationChat(ctx context.Context, i AuthSessionIdentity, r OrganizationChargeRequest, prepare func(Channel) error) (OrganizationCharge, error) {
	var out OrganizationCharge
	if r.OAuth != nil && r.Key != nil || r.Chat == nil || r.QuotaPerUnit != 1 {
		return out, ErrOrganizationInvalidInput
	}
	run := func(s *organizationState, w *OrganizationWallet, c *OrganizationCharge) error {
		if c.ID != 0 {
			return ErrOrganizationIdempotencyConflict
		}
		var ch Channel
		if prepare == nil {
			return ErrOrganizationForbidden
		}
		if err := lockForUpdate(s.tx).Where("id = ? AND status = ?", r.Chat.ChannelID, common.ChannelStatusEnabled).Find(&ch).Error; err != nil {
			return err
		}
		var ability Ability
		if err := lockForUpdate(s.tx).Where(map[string]any{"group": "default", "channel_id": r.Chat.ChannelID, "model": r.Chat.Model, "enabled": true}).Find(&ability).Error; err != nil {
			return err
		}
		if ch.Id == 0 || ability.Model != r.Chat.Model || ability.Group != "default" {
			return ErrOrganizationForbidden
		}
		if err := prepare(ch); err != nil {
			return err
		}
		now := organizationNow().Unix()
		if r.OAuth != nil {
			if !r.OAuth.current() {
				return ErrOrganizationForbidden
			}
		} else if r.Key != nil {
			if now >= r.Key.key.ExpiresAt {
				return ErrOrganizationForbidden
			}
		} else if _, err := validateOrganizationIdentity(s.tx, i, now); err != nil {
			return err
		}
		if now/86400 != c.CreatedAt/86400 {
			return ErrOrganizationConflict
		}
		if err := reserveOrganizationCharge(s, w, c); err != nil {
			return err
		}
		w.Reserved += c.Reserved - c.SubscriptionReserved
		ok, err := dispatchOrganizationCharge(s.tx, w, c)
		if err != nil {
			return err
		}
		if !ok {
			return ErrOrganizationConflict
		}
		row := *r.Chat
		row.ChargeID = c.ID
		row.OAuth = r.OAuth != nil
		if err = s.tx.Create(&row).Error; err != nil {
			return err
		}
		out = *c
		return nil
	}
	var err error
	if r.OAuth != nil {
		err = r.OAuth.admit(ctx, r, run)
	} else if r.Key != nil {
		err = r.Key.admit(ctx, r, run)
	} else {
		err = withOrganizationChargeAdmission(ctx, i, r, run)
	}
	return out, err
}
func FinishOrganizationChat(ctx context.Context, c OrganizationCharge, in, out, actual int64) error {
	return withLockedOrganizationCharge(ctx, c, func(tx *gorm.DB, o Organization, w *OrganizationWallet, r *OrganizationCharge) error {
		if in <= 0 || out < 0 || actual <= 0 || r.State != OrganizationChargeDispatched {
			return ErrOrganizationConflict
		}
		if err := organizationCAS(tx.Model(&OrganizationChatRecord{}).Where("charge_id = ?", r.ID).Updates(map[string]any{"prompt_tokens": in, "completion_tokens": out})); err != nil {
			return err
		}
		return applyOrganizationChargeTransition(tx, o, w, r, OrganizationChargeDispatched, OrganizationChargeSettled, actual)
	})
}

type OrganizationBillingView struct {
	Keys         []OrganizationAPIKey      `json:"keys,omitempty"`
	Subscription *OrganizationSubscription `json:"subscription,omitempty"`
	Active       bool                      `json:"subscription_active"`

	Revision string                    `json:"revision"`
	Role     string                    `json:"role"`
	Policy   OrganizationBillingPolicy `json:"policy"`
	Budget   OrganizationBillingPolicy `json:"budget"`
	Balance  string                    `json:"balance,omitempty"`
	Held     string                    `json:"held,omitempty"`
	Charges  []map[string]any          `json:"charges"`
	Entries  []map[string]any          `json:"entries"`
}

func ReadOrganizationBilling(ctx context.Context, i AuthSessionIdentity, id int64, platform, summary bool, page OrganizationPage) (OrganizationBillingView, error) {
	var v OrganizationBillingView
	err := withOrganizationWithContext(ctx, i, OrganizationCommand{OrganizationID: id}, false, func(s *organizationState) error {
		v.Role = s.role(i.UserID)
		if platform {
			if s.users[i.UserID].Role != common.RoleRootUser {
				return ErrOrganizationForbidden
			}
			v.Role = "root"
		} else if v.Role == "" || s.org.DissolvedAt != 0 {
			return ErrOrganizationNotFound
		}
		if summary {
			if err := s.requireEnabled(); err != nil {
				return err
			}
		}
		v.Revision = strconv.FormatInt(s.org.Revision, 10)
		var err error
		v.Policy, err = s.terms(0)
		if err != nil {
			return err
		}
		v.Budget, err = s.terms(i.UserID)
		if err != nil {
			return err
		}
		if summary {
			return nil
		}
		sub, err := latestOrganizationSubscription(s.tx, id)
		if err != nil {
			return err
		}
		if sub.ID != 0 {
			now := organizationNow().Unix()
			v.Active = now >= sub.StartsAt && now < sub.EndsAt
			v.Subscription = &sub
		}
		f := func(n int64) string { return strconv.FormatInt(n, 10) }
		q := lockForUpdate(s.tx).Where("organization_id = ?", id)
		if v.Role == OrganizationRoleMember {
			q = q.Where("actor_user_id = ?", i.UserID)
		} else {
			w, e := lockOrganizationChargeWallet(s.tx, id)
			if e != nil {
				return e
			}
			v.Balance, v.Held = f(w.Balance), f(w.Reserved)
			var entries []OrganizationWalletEntry
			if e = s.tx.Where("organization_id = ?", id).Order("id desc").Limit(100).Find(&entries).Error; e != nil {
				return e
			}
			for _, r := range entries {
				v.Entries = append(v.Entries, map[string]any{"id": f(r.ID), "kind": r.Kind, "amount": f(r.Amount), "reversal_of": r.ReversalOfID})
			}
		}
		if !platform {
			if v.Role == OrganizationRoleOwner {
				if err = s.listKeys(&v); err != nil {
					return err
				}
			}
			v.Policy.ChannelID = 0
		}
		if page.AfterID > 0 {
			q = q.Where("id < ?", page.AfterID)
		}
		if page.Limit <= 0 || page.Limit > 100 {
			page.Limit = 100
		}
		var rows []OrganizationCharge
		if err = q.Order("id desc").Limit(page.Limit).Find(&rows).Error; err != nil {
			return err
		}
		ids := make([]int64, 0, len(rows))
		for _, r := range rows {
			ids = append(ids, r.ID)
		}
		var records []OrganizationChatRecord
		if len(ids) > 0 {
			if err = lockForUpdate(s.tx).Where("charge_id IN ?", ids).Find(&records).Error; err != nil {
				return err
			}
		}
		chats := make(map[int64]OrganizationChatRecord, len(records))
		for _, row := range records {
			chats[row.ChargeID] = row
		}
		for _, r := range rows {
			chat := chats[r.ID]
			if !r.fundingValid() {
				return ErrOrganizationConflict
			}
			amount := r.Actual
			if r.State == OrganizationChargeReserved || r.State == OrganizationChargeDispatched || r.State == OrganizationChargeReleased {
				amount = r.Reserved
			}
			share := min(amount, r.SubscriptionReserved)
			v.Charges = append(v.Charges, map[string]any{"oauth": chat.OAuth, "key_id": f(r.OrganizationKeyID), "period_id": f(r.SubscriptionID), "subscription_amount": f(share), "wallet_amount": f(amount - share), "id": f(r.ID), "user_id": strconv.Itoa(r.ActorUserID), "state": r.State, "reserved": f(r.Reserved), "actual": f(r.Actual), "model": chat.Model, "created_at": r.CreatedAt, "input": chat.PromptTokens, "output": chat.CompletionTokens})
		}
		_, err = validateOrganizationIdentity(s.tx, i, organizationNow().Unix())
		return err
	})
	return v, err
}
