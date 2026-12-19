package model

import (
	"context"
	"crypto/sha256"
	"fmt"

	"github.com/QuantumNous/new-api/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Only return money and reconciliation identifiers. The request UUID never
// authenticates the caller, and the ledger stores only its scoped digest.
type OrganizationRequestStatus struct {
	RequestID      string `json:"request_id"`
	OrganizationID int64  `json:"organization_id,string"`
	ChargeID       int64  `json:"charge_id,string"`
	State          string `json:"state"`
	Reserved       int64  `json:"reserved,string"`
	Actual         int64  `json:"actual,string"`
}

func organizationRequestDigest(id string, oauth bool, keyID int64) string {
	if oauth {
		id = "org-oauth:" + id
	} else if keyID != 0 {
		id = fmt.Sprintf("org-key:%d:%s", keyID, id)
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(id)))
}

func (s *organizationState) requestStatus(actor int, request string, oauth bool, keyID int64) (OrganizationRequestStatus, error) {
	var out OrganizationRequestStatus
	if id, e := uuid.Parse(request); e != nil || id == uuid.Nil || id.String() != request || actor <= 0 || keyID < 0 || oauth && keyID != 0 {
		return out, ErrOrganizationInvalidInput
	}
	var c OrganizationCharge
	err := lockForUpdate(s.tx).Where("organization_id = ? AND actor_user_id = ? AND organization_key_id = ? AND request_key_hash = ?", s.org.ID, actor, keyID, organizationRequestDigest(request, oauth, keyID)).Find(&c).Error
	if err != nil {
		return out, err
	}
	if c.ID == 0 {
		return out, ErrOrganizationNotFound
	}
	var chat OrganizationChatRecord
	if err = s.tx.Where("charge_id = ?", c.ID).Find(&chat).Error; err != nil {
		return out, err
	}
	if chat.ChargeID == 0 || chat.OAuth != oauth {
		return out, ErrOrganizationNotFound
	}
	return OrganizationRequestStatus{RequestID: request, OrganizationID: s.org.ID, ChargeID: c.ID, State: c.State, Reserved: c.Reserved, Actual: c.Actual}, nil
}

func ReadOrganizationRequestStatus(ctx context.Context, i AuthSessionIdentity, org int64, actor int, request string, oauth bool, keyID int64) (out OrganizationRequestStatus, err error) {
	err = withOrganizationWithContext(ctx, i, OrganizationCommand{OrganizationID: org}, false, func(s *organizationState) error {
		if actor != 0 {
			if s.users[i.UserID].Role != common.RoleRootUser {
				return ErrOrganizationForbidden
			}
		} else {
			if s.member(i.UserID) == nil || s.requireEnabled() != nil {
				return ErrOrganizationNotFound
			}
			actor = i.UserID
		}
		var e error
		out, e = s.requestStatus(actor, request, oauth, keyID)
		if e != nil {
			return e
		}
		_, e = validateOrganizationIdentity(s.tx, i, organizationNow().Unix())
		return e
	})
	return
}

func (a *OrganizationOAuthAccess) RequestStatus(ctx context.Context, org int64, request string) (out OrganizationRequestStatus, err error) {
	err = a.withGrant(ctx, func(tx *gorm.DB) error {
		s, e := a.state(tx, org)
		if e != nil {
			return e
		}
		out, e = s.requestStatus(a.Claims.UserID, request, true, 0)
		return e
	})
	return
}

func OrganizationKeyRequestStatus(ctx context.Context, raw, request string) (out OrganizationRequestStatus, err error) {
	a, e := LookupOrganizationKey(ctx, raw, "", false)
	if e != nil {
		return out, e
	}
	a.model = a.key.Model
	err = a.locked(ctx, func(s *organizationState) error {
		var e error
		out, e = s.requestStatus(a.key.UserID, request, false, a.key.ID)
		if e == nil && organizationNow().Unix() >= a.key.ExpiresAt {
			return ErrOrganizationUnauthenticated
		}
		return e
	})
	return
}
