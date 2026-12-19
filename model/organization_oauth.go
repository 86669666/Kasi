package model

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

type OrganizationOAuthAccess struct {
	Claims                                  OAuthGrantAuthorization
	Revision, MaxQuota                      int64
	PolicyHash                              string
	Models                                  []string
	OrgID, MemberRevision, OwnershipVersion int64
}

type OrganizationOAuthOption struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	Model            string `json:"model"`
	MemberRevision   string `json:"member_revision"`
	OwnershipVersion string `json:"ownership_version"`
	PolicyID         string `json:"policy_id"`
	BudgetID         string `json:"budget_id"`
}

func (a *OrganizationOAuthAccess) current() bool {
	now := time.Now().Unix()
	return now < a.Claims.TokenExpiresAt && now < a.Claims.GrantExpiresAt && now >= a.Claims.NotBefore
}

// Keep the source session and grant locked until the organization operation commits.
func (a *OrganizationOAuthAccess) withGrant(ctx context.Context, run func(*gorm.DB) error) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	c := a.Claims
	if c.Activate || a.Revision <= 0 || a.PolicyHash == "" || a.MaxQuota <= 0 || !slices.Contains(c.Scopes, "organization:inference") || !slices.Contains(c.Scopes, "inference:write") || !slices.Contains(c.Scopes, "models:read") {
		return ErrOrganizationForbidden
	}
	return withCurrentOAuthGrant(ctx, OAuthGrantRef(c.Issuer, c.GrantID), c.UserID, func(tx *gorm.DB, _ *User, _ *UserSession, g *OAuthGrant) error {
		if g.State != "active" || g.PolicyHash != a.PolicyHash || g.Revision != a.Revision || !oauthGrantMatchesClaims(g, c, time.Now().Unix()) {
			return ErrOrganizationForbidden
		}
		if err := run(tx); err != nil {
			return err
		}
		if !a.current() {
			return ErrOrganizationForbidden
		}
		return nil
	})
}

func (a *OrganizationOAuthAccess) state(tx *gorm.DB, id int64) (*organizationState, error) {
	s := &organizationState{tx: tx}
	if id <= 0 {
		return nil, ErrOrganizationForbidden
	}
	if err := lockForUpdate(tx).Where("id = ?", id).Find(&s.org).Error; err != nil {
		return nil, err
	}
	if err := lockForUpdate(tx).Where("organization_id = ? AND user_id = ? AND removed_at = 0", id, a.Claims.UserID).Find(&s.members).Error; err != nil {
		return nil, err
	}
	m := s.member(a.Claims.UserID)
	if s.org.ID == 0 || s.requireEnabled() != nil || m == nil {
		return nil, ErrOrganizationForbidden
	}
	if a.OrgID != 0 && (a.OrgID != id || m.Revision != a.MemberRevision || s.org.OwnershipVersion != a.OwnershipVersion) {
		return nil, ErrOrganizationConflict
	}
	return s, nil
}

func (a *OrganizationOAuthAccess) allows(name string) bool {
	return name != "" && (slices.Equal(a.Models, []string{"@group"}) || slices.Contains(a.Models, name))
}

func (a *OrganizationOAuthAccess) view(s *organizationState) (OrganizationBillingView, error) {
	var v OrganizationBillingView
	var err error
	v.Policy, err = s.terms(0)
	if err != nil {
		return v, err
	}
	v.Budget, err = s.terms(a.Claims.UserID)
	if err != nil {
		return v, err
	}
	if v.Policy.Monthly <= 0 || v.Budget.Monthly <= 0 || !a.allows(v.Policy.Model) {
		return v, ErrOrganizationForbidden
	}
	return v, nil
}

func (a *OrganizationOAuthAccess) Options(ctx context.Context) ([]OrganizationOAuthOption, error) {
	out := []OrganizationOAuthOption{}
	err := a.withGrant(ctx, func(tx *gorm.DB) error {
		var ids []int64
		if e := tx.Model(&OrganizationMember{}).Where("user_id = ? AND removed_at = 0", a.Claims.UserID).Order("organization_id").Pluck("organization_id", &ids).Error; e != nil {
			return e
		}
		f := func(n int64) string { return strconv.FormatInt(n, 10) }
		for _, id := range ids {
			s, e := a.state(tx, id)
			if e == ErrOrganizationForbidden {
				continue
			}
			if e != nil {
				return e
			}
			v, e := a.view(s)
			if e == ErrOrganizationForbidden {
				continue
			}
			if e != nil {
				return e
			}
			out = append(out, OrganizationOAuthOption{ID: f(id), Name: s.org.Name, Model: v.Policy.Model, MemberRevision: f(v.Budget.MemberRevision), OwnershipVersion: f(s.org.OwnershipVersion), PolicyID: f(v.Policy.ID), BudgetID: f(v.Budget.ID)})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (a *OrganizationOAuthAccess) Billing(ctx context.Context) (OrganizationBillingView, error) {
	var v OrganizationBillingView
	err := a.withGrant(ctx, func(tx *gorm.DB) error {
		s, e := a.state(tx, a.OrgID)
		if e != nil {
			return e
		}
		v, e = a.view(s)
		return e
	})
	return v, err
}

func (a *OrganizationOAuthAccess) admit(ctx context.Context, r OrganizationChargeRequest, run func(*organizationState, *OrganizationWallet, *OrganizationCharge) error) error {
	id, err := uuid.Parse(r.RequestKey)
	if err != nil || id == uuid.Nil || id.String() != r.RequestKey || r.OrganizationID != a.OrgID || r.Reserve <= 0 || r.Reserve > common.MaxWalletQuota {
		return ErrOrganizationInvalidInput
	}
	if !a.allows(r.Chat.Model) {
		return ErrOrganizationForbidden
	}
	if r.Reserve > a.MaxQuota {
		return ErrOrganizationChargeFunds
	}
	return a.withGrant(ctx, func(tx *gorm.DB) error {
		s, e := a.state(tx, a.OrgID)
		if e != nil {
			return e
		}
		w, e := lockOrganizationChargeWallet(tx, a.OrgID)
		if e != nil {
			return e
		}
		// Deduplicate per actor across token rotation, grant replacement and organization switches.
		hash := fmt.Sprintf("%x", sha256.Sum256([]byte("org-oauth:"+r.RequestKey)))
		uid := a.Claims.UserID
		var prior OrganizationCharge
		if e = lockForUpdate(tx).Where("actor_user_id = ? AND request_key_hash = ?", uid, hash).Find(&prior).Error; e != nil {
			return e
		}
		if prior.ID != 0 {
			return ErrOrganizationIdempotencyConflict
		}
		binding, e := common.Marshal([]any{a.OrgID, uid, a.MemberRevision, a.OwnershipVersion, OAuthGrantRef(a.Claims.Issuer, a.Claims.GrantID), hash, r.PolicyHash, r.RequestHash, r.Reserve})
		if e != nil {
			return e
		}
		c := OrganizationCharge{OrganizationID: a.OrgID, WalletID: w.ID, ActorUserID: uid, RequestKeyHash: hash, BindingHash: fmt.Sprintf("%x", sha256.Sum256(binding)), PolicyHash: r.PolicyHash, QuotaPerUnit: 1, Reserved: r.Reserve}
		if e = s.checkOrganizationBudget(&c, r.Chat); e != nil {
			return e
		}
		return run(s, w, &c)
	})
}
