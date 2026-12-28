package model

import (
	"context"
	"regexp"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// Policy rows are immutable. User 0 sets the platform contract for the organization channel.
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
type OrganizationCacheUsage struct {
	Read  int64 `gorm:"column:cache_read_tokens"`
	Write int64 `gorm:"column:cache_write_tokens"`
	Long  int64 `gorm:"column:cache_long_tokens"`
}
type OrganizationChatRecord struct {
	RouteVersion           string `gorm:"size:64"`
	InputRate              int64
	OutputRate             int64
	MaxTokens              int
	OrganizationCacheUsage `gorm:"embedded"`
	UpstreamModel          string `gorm:"size:128"`
	CacheReadRate          int64
	CacheWriteRate         int64
	CacheLongRate          int64
	OAuth                  bool  `gorm:"not null;default:false"`
	ChargeID               int64 `gorm:"primaryKey;autoIncrement:false"`
	PolicyID               int64
	BudgetID               int64
	Model                  string `gorm:"size:128"`
	ChannelID              int64
	Stream                 bool
	PromptTokens           int64
	CompletionTokens       int64
}

// Bind the funding split and the original dispatch to the verified decision.
// No payer fields are accepted from the operator.
type OrganizationChargeSnapshot struct {
	Actor                int    `json:"actor,string"`
	State                string `json:"state"`
	Reserved             int64  `json:"reserved,string"`
	SubscriptionID       int64  `json:"period_id,string"`
	SubscriptionReserved int64  `json:"subscription_reserved,string"`
	DispatchedAt         int64  `json:"dispatched_at,string"`
}

func (r OrganizationCharge) reconciliationSnapshot() OrganizationChargeSnapshot {
	return OrganizationChargeSnapshot{Actor: r.ActorUserID, State: r.State, Reserved: r.Reserved, SubscriptionID: r.SubscriptionID, SubscriptionReserved: r.SubscriptionReserved, DispatchedAt: r.DispatchedAt}
}

const organizationReviewDelay = 15 * 60

func (r OrganizationCharge) reviewable(now int64) bool {
	return r.State == OrganizationChargeDispatched && r.DispatchedAt > 0 && r.DispatchedAt <= now-organizationReviewDelay && r.Actual == 0 && r.SettledAt == 0 && r.ReleasedAt == 0 && r.RefundedAt == 0
}

var billingIdentifier = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,95}$")

func mutateOrganizationBilling(i AuthSessionIdentity, c OrganizationCommand, op *organizationExecution) error {
	if err := validateOrganizationCommand(op.action, c); err != nil {
		return err
	}
	return withOrganization(i, c, true, func(s *organizationState) error {
		t := c.Billing
		p := OrganizationBillingPolicy{OrganizationID: s.org.ID, UserID: c.TargetUserID, OrganizationBillingTerms: t}
		if s.org.DissolvedAt != 0 && op.action != "billing_refund" {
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
		var to, before string
		binding := s.binding(c)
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
			if chat.ChargeID == 0 || chat.Model == "" || !charge.fundingValid() {
				return ErrOrganizationForbidden
			}
			binding.Charge = charge.reconciliationSnapshot()
			before = charge.State
			switch {
			case op.action == "billing_refund" && charge.Actual > 0 && charge.SettledAt > 0 && charge.RefundedAt == 0 && charge.ReleasedAt == 0 && charge.State == OrganizationChargeSettled && t.Decision == "refund" && t.Actual == charge.Actual:
				to = OrganizationChargeRefunded
			case op.action == "billing_resolve" && charge.reviewable(organizationNow().Unix()):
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
		if err := s.authorize(op.action, c, binding); err != nil {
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
		subject := c.TargetUserID
		if to != "" {
			subject = charge.ActorUserID
		}
		return s.event("organization."+op.action, subject, "billing", p.ID, 0, before, to, op.action, "", 0)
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
func (s *organizationState) budgetCharges(now time.Time) (*gorm.DB, int64) {
	now = now.UTC()
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).Unix()
	query := lockForUpdate(s.tx).Model(&OrganizationCharge{}).
		Select("state,actor_user_id,reserved,actual,created_at").
		Where("organization_id = ? AND created_at >= ? AND state IN ?", s.org.ID, start,
			[]string{OrganizationChargeReserved, OrganizationChargeDispatched, OrganizationChargeSettled})
	return query, now.Truncate(24 * time.Hour).Unix()
}

type OrganizationMemberUsage struct {
	DailyUsed   int64 `json:"daily_used,string"`
	DailyHeld   int64 `json:"daily_held,string"`
	MonthlyUsed int64 `json:"monthly_used,string"`
	MonthlyHeld int64 `json:"monthly_held,string"`
}

func (s *organizationState) memberUsage(uid int, now time.Time) (*OrganizationMemberUsage, error) {
	query, day := s.budgetCharges(now)
	rows, err := query.Where("actor_user_id = ?", uid).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var u OrganizationMemberUsage
	for rows.Next() {
		var r OrganizationCharge
		if err := rows.Scan(&r.State, &r.ActorUserID, &r.Reserved, &r.Actual, &r.CreatedAt); err != nil {
			return nil, err
		}
		monthTotal, dayTotal, amount := &u.MonthlyHeld, &u.DailyHeld, r.Reserved
		if r.State == OrganizationChargeSettled {
			monthTotal, dayTotal, amount = &u.MonthlyUsed, &u.DailyUsed, r.Actual
		}
		if amount < 0 || amount > common.MaxWalletQuota-u.MonthlyHeld-u.MonthlyUsed {
			return nil, ErrOrganizationConflict
		}
		*monthTotal += amount
		if r.CreatedAt >= day {
			*dayTotal += amount
		}
	}
	return &u, rows.Err()
}

func (s *organizationState) checkOrganizationBudget(c *OrganizationCharge, chat *OrganizationChatRecord) error {
	p, err := s.terms(0)
	if err != nil {
		return err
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
	available, err := s.remainingOrganizationBudget(c, p, b)
	if err != nil {
		return err
	}
	if c.Reserved > available {
		return ErrOrganizationChargeFunds
	}
	return nil
}
func (s *organizationState) remainingOrganizationBudget(c *OrganizationCharge, p, b OrganizationBillingPolicy) (int64, error) {
	available := int64(common.MaxWalletQuota)
	now := organizationNow().UTC()
	if c.ID == 0 {
		c.CreatedAt = now.Unix()
	}
	query, day := s.budgetCharges(now)
	var rows []OrganizationCharge
	if err := query.Where("id <> ?", c.ID).Find(&rows).Error; err != nil {
		return 0, err
	}
	for _, limit := range []OrganizationBillingPolicy{p, b} {
		if limit.Single > 0 {
			available = min(available, limit.Single)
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
				return 0, ErrOrganizationChargeFunds
			}
			monthly -= n
			if limit.Daily > 0 && r.CreatedAt >= day {
				daily -= n
				if daily < 0 {
					return 0, ErrOrganizationChargeFunds
				}
			}
		}
		available = min(available, monthly)
		if limit.Daily > 0 {
			available = min(available, daily)
		}
	}
	return available, nil
}

func DispatchOrganizationChat(ctx context.Context, i AuthSessionIdentity, r OrganizationChargeRequest, ch OrganizationChannel, prepare func(OrganizationCharge) error) (OrganizationCharge, error) {
	var out OrganizationCharge
	if r.OAuth != nil && r.Key != nil || r.Chat == nil || r.QuotaPerUnit != 1 {
		return out, ErrOrganizationInvalidInput
	}
	run := func(s *organizationState, w *OrganizationWallet, c *OrganizationCharge) error {
		if c.ID != 0 {
			return ErrOrganizationIdempotencyConflict
		}
		if prepare == nil || ch.OrganizationID != c.OrganizationID || ch.Model != r.Chat.Model || ch.ChannelID != r.Chat.ChannelID || ch.Key == "" {
			return ErrOrganizationForbidden
		}
		if err := ch.checkCredential(s.tx); err != nil {
			return err
		}
		if err := prepare(*c); err != nil {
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
		row.UpstreamModel = ch.Upstream
		row.CacheReadRate, row.CacheWriteRate, row.CacheLongRate = ch.CacheReadRate, ch.CacheWriteRate, ch.CacheLongRate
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
	return FinishOrganizationChatUsage(ctx, c, in, out, actual, OrganizationCacheUsage{})
}
func FinishOrganizationChatUsage(ctx context.Context, c OrganizationCharge, in, out, actual int64, cache OrganizationCacheUsage) error {
	return withLockedOrganizationCharge(ctx, c, func(tx *gorm.DB, o Organization, w *OrganizationWallet, r *OrganizationCharge) error {
		if min(cache.Read, cache.Write, cache.Long) < 0 || cache.Read > in || cache.Write > in-cache.Read || cache.Long > cache.Write || in <= 0 || out < 0 || actual <= 0 || r.State != OrganizationChargeDispatched {
			return ErrOrganizationConflict
		}
		if err := organizationCAS(tx.Model(&OrganizationChatRecord{}).Where("charge_id = ?", r.ID).Updates(map[string]any{"prompt_tokens": in, "completion_tokens": out, "cache_read_tokens": cache.Read, "cache_write_tokens": cache.Write, "cache_long_tokens": cache.Long})); err != nil {
			return err
		}
		return applyOrganizationChargeTransition(tx, o, w, r, OrganizationChargeDispatched, OrganizationChargeSettled, actual)
	})
}

type OrganizationBillingView struct {
	MemberUsage  *OrganizationMemberUsage  `json:"member_usage,omitempty"`
	WalletNext   string                    `json:"wallet_next_after_id,omitempty"`
	KeyReceipt   *OrganizationKeyReceipt   `json:"key_receipt,omitempty"`
	CanSettle    bool                      `json:"can_settle,omitempty"`
	Next         string                    `json:"next_after_id,omitempty"`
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
		if page.KeyRequestID != "" && (platform || v.Role != OrganizationRoleOwner) || page.WalletAfterID > 0 && v.Role == OrganizationRoleMember {
			return ErrOrganizationForbidden
		}
		if page.WalletAfterID < 0 {
			return ErrOrganizationInvalidInput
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
			v.CanSettle = platform && s.requireEnabled() != nil && w.Balance > 0 && w.Reserved == 0
			walletQuery := s.tx.Where("organization_id = ?", id)
			if page.WalletAfterID > 0 {
				walletQuery = walletQuery.Where("id < ?", page.WalletAfterID)
			}
			limit := page.Limit
			if limit <= 0 || limit > 100 {
				limit = 100
			}
			if e = walletQuery.Order("id desc").Limit(limit + 1).Find(&entries).Error; e != nil {
				return e
			}
			if len(entries) > limit {
				entries = entries[:limit]
				v.WalletNext = f(entries[limit-1].ID)
			}
			for _, r := range entries {
				v.Entries = append(v.Entries, map[string]any{"id": f(r.ID), "kind": r.Kind, "amount": f(r.Amount), "reversal_of": r.ReversalOfID})
			}
		}
		if !platform {
			if v.Role == OrganizationRoleOwner {
				if err = s.listKeys(&v, page.KeyRequestID); err != nil {
					return err
				}
			}
			v.Policy.ChannelID = 0
		}
		if page.PendingBilling || page.ChargeID != 0 {
			if !platform {
				return ErrOrganizationForbidden
			}
			if page.ChargeID != 0 {
				if page.ChargeID < 0 || page.PendingBilling || page.AfterID != 0 {
					return ErrOrganizationInvalidInput
				}
				q = q.Where("id = ?", page.ChargeID)
			} else {
				q = q.Where("state = ? AND id IN (?)", OrganizationChargeDispatched, s.tx.Model(&OrganizationChatRecord{}).Select("charge_id"))
			}
		}
		if page.AfterID > 0 {
			q = q.Where("id < ?", page.AfterID)
		}
		if page.Limit <= 0 || page.Limit > 100 {
			page.Limit = 100
		}
		var rows []OrganizationCharge
		if err = q.Order("id desc").Limit(page.Limit + 1).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) > page.Limit {
			rows = rows[:page.Limit]
			v.Next = f(rows[len(rows)-1].ID)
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
		var history map[int64][]billingDecision
		if platform && len(ids) > 0 {
			history, err = s.billingHistory(ids)
			if err != nil {
				return err
			}
		}
		snapshot := organizationNow()
		if v.Budget.ID != 0 {
			v.MemberUsage, err = s.memberUsage(i.UserID, snapshot)
			if err != nil {
				return err
			}
		}
		now := snapshot.Unix()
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
			row := map[string]any{"oauth": chat.OAuth, "key_id": f(r.OrganizationKeyID), "period_id": f(r.SubscriptionID), "subscription_amount": f(share), "wallet_amount": f(amount - share), "id": f(r.ID), "user_id": strconv.Itoa(r.ActorUserID), "state": r.State, "reserved": f(r.Reserved), "actual": f(r.Actual), "model": chat.Model, "created_at": r.CreatedAt, "input": chat.PromptTokens, "output": chat.CompletionTokens}
			if chat.CacheReadRate > 0 && chat.PromptTokens > 0 {
				row["cache_read_tokens"], row["cache_write_tokens"], row["cache_12h_tokens"] = chat.Read, chat.Write, chat.Long
				row["cache_read_rate"], row["cache_write_rate"], row["cache_12h_rate"] = f(chat.CacheReadRate), f(chat.CacheWriteRate), f(chat.CacheLongRate)
			}
			row["settled_at"], row["released_at"], row["refunded_at"] = r.SettledAt, r.ReleasedAt, r.RefundedAt
			if platform && chat.ChargeID != 0 {
				row["channel_id"] = f(chat.ChannelID)
				if chat.RouteVersion != "" {
					row["route_version"] = chat.RouteVersion
					row["input_rate"] = f(chat.InputRate)
					row["output_rate"] = f(chat.OutputRate)
					row["max_tokens"] = chat.MaxTokens
				}
				row["dispatch"] = r.reconciliationSnapshot()
				row["reviewable"] = r.reviewable(now)
				row["history"] = history[r.ID]
			}
			v.Charges = append(v.Charges, row)
		}
		_, err = validateOrganizationIdentity(s.tx, i, organizationNow().Unix())
		return err
	})
	return v, err
}

type billingDecision struct {
	ChargeID int64  `json:"-"`
	Operator int    `json:"operator,string" gorm:"column:operator_id"`
	At       int64  `json:"at" gorm:"column:operated_at"`
	Decision string `json:"decision"`
	Actual   int64  `json:"actual,string"`
	Evidence string `json:"evidence"`
	EventID  int64  `json:"event_id,string"`
}

// The original policy row and governance event commit together. Older events
// also use the policy ID, even when their subject wasn't recorded.
func (s *organizationState) billingHistory(ids []int64) (map[int64][]billingDecision, error) {
	var decisions []billingDecision
	err := s.tx.Table("organization_billing_policies AS p").
		Select("p.charge_id, p.decision, p.actual, p.evidence, e.id AS event_id, e.actor_user_id AS operator_id, e.created_at AS operated_at").
		Joins("JOIN organization_events AS e ON e.organization_id = p.organization_id AND e.object_id = p.id AND e.organization_revision = p.revision").
		Where("p.organization_id = ? AND p.charge_id IN ? AND e.object_kind = ? AND e.action IN ?", s.org.ID, ids, "billing", []string{"organization.billing_resolve", "organization.billing_refund"}).
		Order("e.id ASC").Scan(&decisions).Error
	if err != nil {
		return nil, err
	}
	result := make(map[int64][]billingDecision)
	for _, d := range decisions {
		result[d.ChargeID] = append(result[d.ChargeID], d)
	}
	return result, nil
}
