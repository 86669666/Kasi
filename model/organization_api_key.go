package model

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// OrganizationAPIKey never participates in personal token lookup.
type OrganizationAPIKey struct {
	ID               int64  `json:"id,string"`
	OrganizationID   int64  `gorm:"uniqueIndex:org_key_request" json:"-"`
	RequestID        string `gorm:"size:36;uniqueIndex:org_key_request" json:"-"`
	Digest           string `gorm:"size:64;uniqueIndex" json:"-"`
	OwnerID          int    `json:"-"`
	OwnershipVersion int64  `json:"-"`
	UserID           int    `json:"user_id,string"`
	MemberRevision   int64  `json:"-"`
	AuthVersion      int64  `json:"-"`
	Model            string `json:"model"`
	Scope            string `json:"scope"`
	State            string `json:"state"`
	ExpiresAt        int64  `json:"expires_at"`
	Quota            int64  `json:"quota,string"`
	Remaining        int64  `gorm:"-" json:"remaining,string"`
}

func manageOrganizationKey(i AuthSessionIdentity, c OrganizationCommand, op *organizationExecution) error {
	return withOrganization(i, c, true, func(s *organizationState) error {
		if err := s.requireOwner(); err != nil {
			return err
		}
		if s.org.DissolvedAt != 0 {
			return ErrOrganizationTerminal
		}
		var k OrganizationAPIKey
		b := s.binding(c)
		if op.action == "key_create" {
			id, e := uuid.Parse(c.WalletRequestID)
			if e != nil || id == uuid.Nil || id.String() != c.WalletRequestID || c.SubscriptionDays < 1 || c.SubscriptionDays > 366 || c.WalletAmount <= 0 || c.WalletAmount > common.MaxWalletQuota || (c.Billing.Decision != "chat" && c.Billing.Decision != "chat_stream") || c.Billing.Model == "" {
				return ErrOrganizationInvalidInput
			}
			if err := lockForUpdate(s.tx).Where("organization_id = ? AND request_id = ?", s.org.ID, c.WalletRequestID).Find(&k).Error; err != nil {
				return err
			}
			if k.ID != 0 {
				return ErrOrganizationIdempotencyConflict
			}
			if err := s.requireEnabled(); err != nil {
				return err
			}
			m := s.member(c.TargetUserID)
			if m == nil || !s.activeUser(c.TargetUserID) {
				return ErrOrganizationNotFound
			}
			p, e := s.terms(0)
			if e != nil {
				return e
			}
			budget, e := s.terms(c.TargetUserID)
			if e != nil {
				return e
			}
			if p.Model != c.Billing.Model || p.Monthly <= 0 || budget.Monthly <= 0 {
				return ErrOrganizationForbidden
			}
			b.ToMemberRevision = m.Revision
			b.OwnershipVersion = s.org.OwnershipVersion
			k = OrganizationAPIKey{OrganizationID: s.org.ID, RequestID: c.WalletRequestID, OwnerID: i.UserID, OwnershipVersion: b.OwnershipVersion, UserID: m.UserID, MemberRevision: m.Revision, AuthVersion: s.users[m.UserID].AuthVersion, Model: p.Model, Scope: c.Billing.Decision, Quota: c.WalletAmount, ExpiresAt: s.now + c.SubscriptionDays*86400}
		} else {
			if err := lockForUpdate(s.tx).Where("organization_id = ? AND id = ?", s.org.ID, c.KeyID).Find(&k).Error; err != nil {
				return err
			}
			if k.ID == 0 {
				return ErrOrganizationNotFound
			}
		}
		from := k.State
		switch op.action {
		case "key_create":
			k.State = "active"
		case "key_enable":
			if from != "disabled" || !s.keyAuthorized(k) {
				return ErrOrganizationConflict
			}
			k.State = "active"
		case "key_disable":
			if from != "active" {
				return ErrOrganizationConflict
			}
			k.State = "disabled"
		case "key_revoke":
			if from == "revoked" {
				return ErrOrganizationConflict
			}
			k.State = "revoked"
		default:
			return ErrOrganizationInvalidInput
		}
		if err := s.authorize(op.action, c, b); err != nil {
			return err
		}
		if err := s.advance(c); err != nil {
			return err
		}
		if k.ID == 0 {
			var bytes [32]byte
			rand.Read(bytes[:])
			raw := "orgk_" + hex.EncodeToString(bytes[:])
			k.Digest = fmt.Sprintf("%x", sha256.Sum256([]byte(raw)))
			if err := s.tx.Create(&k).Error; err != nil {
				return err
			}
			op.receipt.Secret = raw
		} else if err := organizationCAS(s.tx.Model(&k).Where("state = ?", from).Update("state", k.State)); err != nil {
			return err
		}
		return s.event("organization."+op.action, k.UserID, "api_key", k.ID, 0, from, k.State, op.action, "", 0)
	}, op)
}

// Use the locked charge ledger as the single source of truth, including
// outstanding reservations and refunds from previous subscription periods.
func (s *organizationState) keyRemaining(k OrganizationAPIKey) (int64, error) {
	rows, err := lockForUpdate(s.tx).Model(&OrganizationCharge{}).Select("state", "reserved", "actual").Where("organization_id = ? AND organization_key_id = ? AND state IN ?", s.org.ID, k.ID, []string{OrganizationChargeReserved, OrganizationChargeDispatched, OrganizationChargeSettled}).Rows()
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	left := k.Quota
	for rows.Next() {
		var row OrganizationCharge
		if err := rows.Scan(&row.State, &row.Reserved, &row.Actual); err != nil {
			return 0, err
		}
		n := row.Reserved
		if row.State == OrganizationChargeSettled {
			n = row.Actual
		}
		if n < 0 || n > left {
			return 0, ErrOrganizationConflict
		}
		left -= n
	}
	return left, rows.Err()
}

func (s *organizationState) keyAuthorized(k OrganizationAPIKey) bool {
	m := s.member(k.UserID)
	return k.ExpiresAt > s.now && s.activeUser(k.UserID) && s.activeUser(k.OwnerID) &&
		s.users[k.UserID].AuthVersion == k.AuthVersion && s.requireEnabled() == nil &&
		s.org.OwnerUserID == k.OwnerID && s.org.OwnershipVersion == k.OwnershipVersion &&
		m != nil && m.Revision == k.MemberRevision
}

type OrganizationKeyReceipt struct {
	ID    int64  `json:"id,string"`
	State string `json:"state"`
}

func (s *organizationState) listKeys(v *OrganizationBillingView, requestID string) error {
	if requestID != "" {
		id, err := uuid.Parse(requestID)
		if err != nil || id == uuid.Nil || id.String() != requestID {
			return ErrOrganizationInvalidInput
		}
		var k OrganizationAPIKey
		if err := lockForUpdate(s.tx).Select("id", "state").Where("organization_id = ? AND owner_id = ? AND request_id = ?", s.org.ID, s.identity.UserID, requestID).Find(&k).Error; err != nil {
			return err
		}
		if k.ID != 0 {
			v.KeyReceipt = &OrganizationKeyReceipt{ID: k.ID, State: k.State}
		}
	}
	if err := lockForUpdate(s.tx).Where("organization_id = ? AND state <> ?", s.org.ID, "revoked").Order("id desc").Find(&v.Keys).Error; err != nil {
		return err
	}
	// Read the member accounts in one snapshot. Enabling and spending take user locks before the organization lock.
	if len(v.Keys) > 0 {
		var subjects []User
		keys := s.tx.Model(&OrganizationAPIKey{}).Select("user_id").Where("organization_id = ? AND state <> ?", s.org.ID, "revoked")
		if err := s.tx.Select("id", "status", "auth_version").Where("id IN (?)", keys).Find(&subjects).Error; err != nil {
			return err
		}
		for _, u := range subjects {
			s.users[u.Id] = u
		}
	}
	s.now = organizationNow().Unix()
	for j := range v.Keys {
		k := &v.Keys[j]
		if k.ExpiresAt <= s.now {
			k.State = "expired"
		} else if !s.keyAuthorized(*k) {
			k.State = "invalid"
		}
		if v.KeyReceipt != nil && v.KeyReceipt.ID == k.ID {
			v.KeyReceipt.State = k.State
		}
		left, err := s.keyRemaining(*k)
		if err != nil {
			return err
		}
		k.Remaining = left
	}
	return nil
}

type OrganizationKeyAccess struct {
	key    OrganizationAPIKey
	model  string
	stream bool
}

func LookupOrganizationKey(ctx context.Context, raw, model string, stream bool) (*OrganizationKeyAccess, error) {
	if !strings.HasPrefix(raw, "orgk_") || len(raw) != 69 {
		return nil, ErrOrganizationUnauthenticated
	}
	var k OrganizationAPIKey
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(raw)))
	if err := DB.WithContext(ctx).Where("digest = ?", digest).Find(&k).Error; err != nil {
		return nil, err
	}
	if k.ID == 0 || k.Digest != digest {
		return nil, ErrOrganizationUnauthenticated
	}
	return &OrganizationKeyAccess{k, model, stream}, nil
}

// No session or caller-supplied organization selector on the key path.
func (a *OrganizationKeyAccess) locked(ctx context.Context, run func(*organizationState) error) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	k := a.key
	if k.ID <= 0 {
		return ErrOrganizationUnauthenticated
	}
	return DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if common.UsingMainDatabase(common.DatabaseTypeSQLite) {
			if err := tx.Model(&User{}).Where("id = ?", k.UserID).UpdateColumn("auth_version", gorm.Expr("auth_version")).Error; err != nil {
				return err
			}
		}
		s := &organizationState{tx: tx, users: map[int]User{}}
		var users []User
		if err := lockForUpdate(tx).Where("id IN ?", []int{k.OwnerID, k.UserID}).Order("id").Find(&users).Error; err != nil {
			return err
		}
		for _, u := range users {
			s.users[u.Id] = u
		}
		if err := lockForUpdate(tx).First(&s.org, k.OrganizationID).Error; err != nil {
			return err
		}
		if err := lockForUpdate(tx).Where("organization_id = ? AND user_id IN ?", k.OrganizationID, []int{k.UserID, k.OwnerID}).Order("user_id").Find(&s.members).Error; err != nil {
			return err
		}
		var current OrganizationAPIKey
		if err := lockForUpdate(tx).Where("id = ?", k.ID).Find(&current).Error; err != nil {
			return err
		}
		s.now = organizationNow().Unix()
		if current != k || k.State != "active" || !s.keyAuthorized(k) {
			return ErrOrganizationUnauthenticated
		}
		if k.Model != a.model || k.Scope != "chat_stream" && (k.Scope != "chat" || a.stream) {
			return ErrOrganizationForbidden
		}
		return run(s)
	})
}

func (a *OrganizationKeyAccess) Billing(ctx context.Context) (OrganizationBillingView, error) {
	var v OrganizationBillingView
	err := a.locked(ctx, func(s *organizationState) error {
		var e error
		v.Policy, e = s.terms(0)
		if e != nil {
			return e
		}
		v.Budget, e = s.terms(a.key.UserID)
		return e
	})
	return v, err
}

func (a *OrganizationKeyAccess) admit(ctx context.Context, r OrganizationChargeRequest, run func(*organizationState, *OrganizationWallet, *OrganizationCharge) error) error {
	k := a.key
	id, err := uuid.Parse(r.RequestKey)
	if err != nil || id == uuid.Nil || id.String() != r.RequestKey || r.Reserve <= 0 || r.Reserve > common.MaxWalletQuota || r.Chat.Model != a.model || r.Chat.Stream != a.stream {
		return ErrOrganizationInvalidInput
	}
	return a.locked(ctx, func(s *organizationState) error {
		w, e := lockOrganizationChargeWallet(s.tx, s.org.ID)
		if e != nil {
			return e
		}
		hash := organizationRequestDigest(r.RequestKey, false, k.ID)
		var prior OrganizationCharge
		if e = lockForUpdate(s.tx).Where("actor_user_id = ? AND request_key_hash = ?", k.UserID, hash).Find(&prior).Error; e != nil {
			return e
		}
		if prior.ID != 0 {
			return ErrOrganizationIdempotencyConflict
		}
		left, e := s.keyRemaining(k)
		if e != nil {
			return e
		}
		if left < r.Reserve {
			return ErrOrganizationChargeFunds
		}
		binding, e := common.Marshal([]any{k.OrganizationID, k.ID, k.UserID, hash, r.PolicyHash, r.RequestHash, r.Reserve})
		if e != nil {
			return e
		}
		c := OrganizationCharge{OrganizationID: k.OrganizationID, OrganizationKeyID: k.ID, WalletID: w.ID, ActorUserID: k.UserID, RequestKeyHash: hash, BindingHash: fmt.Sprintf("%x", sha256.Sum256(binding)), PolicyHash: r.PolicyHash, QuotaPerUnit: 1, Reserved: r.Reserve}
		if e = s.checkOrganizationBudget(&c, r.Chat); e != nil {
			return e
		}
		return run(s, w, &c)
	})
}
