package model

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// TokenRouting is the complete allowlist of writable fields in user view.
type TokenRouting struct {
	Group           string   `json:"group"`
	AutoGroups      []string `json:"auto_groups"`
	CrossGroupRetry bool     `json:"cross_group_retry"`
}

type UserViewToken struct {
	ID       int    `json:"id"`
	Name     string `json:"name"`
	Masked   string `json:"masked"`
	Revision string `json:"revision"`
	TokenRouting
}

func userViewToken(token *Token, ownerGroup string) (UserViewToken, error) {
	groups, err := token.GetAutoGroups()
	if err != nil {
		return UserViewToken{}, err
	}
	if groups == nil {
		groups = []string{}
	}
	routing := TokenRouting{Group: token.Group, AutoGroups: groups, CrossGroupRetry: token.CrossGroupRetry}
	raw, err := common.Marshal([]any{token.UserId, ownerGroup, token.Id, token.Name, routing})
	if err != nil {
		return UserViewToken{}, err
	}
	return UserViewToken{ID: token.Id, Name: token.Name, Masked: token.GetMaskedKey(), Revision: fmt.Sprintf("%x", sha256.Sum256(raw)), TokenRouting: routing}, nil
}

// Exclude OAuth-issued credentials from this surface, including its count.
func UserViewTokens(ctx context.Context, user *User, start, limit int) ([]UserViewToken, int64, error) {
	db := DB.WithContext(ctx)
	if err := validateOAuthDerivedTokenStore(db, time.Now().Unix()); err != nil {
		return nil, 0, err
	}
	derived := db.Model(&OAuthDerivedTokenSource{}).Select("token_id").Where("token_id IS NOT NULL")
	query := db.Model(&Token{}).Where("user_id = ? AND id NOT IN (?)", user.Id, derived)
	var count int64
	if err := query.Count(&count).Error; err != nil {
		return nil, 0, err
	}
	var tokens []Token
	if err := query.Order("id DESC").Offset(start).Limit(limit).Find(&tokens).Error; err != nil {
		return nil, 0, err
	}
	result := make([]UserViewToken, 0, len(tokens))
	for i := range tokens {
		// A partial issuance can retain the key reference but lose its token ID.
		// Apply the same source check as a write before exposing any metadata.
		source, err := oauthTokenSource(db, &tokens[i], false)
		if tokens[i].Key == "" || err != nil || source != nil {
			return nil, 0, ErrOAuthDerivedTokenUnknown
		}
		item, err := userViewToken(&tokens[i], user.Group)
		if err != nil {
			return nil, 0, err
		}
		result = append(result, item)
	}
	return result, count, nil
}

var ErrUserViewConflict = errors.New("user view routing changed")

func UpdateUserViewRouting(ctx context.Context, actor AuthSessionIdentity, userID, tokenID int, revision string, next TokenRouting, allowed func(string, TokenRouting) bool) (TokenRouting, error) {
	var previous TokenRouting
	var key string
	if _, pat := ParseAccessTokenSessionID(actor.SessionID); pat || actor.UserID == userID || userID <= 0 || tokenID <= 0 {
		return previous, ErrUserSessionInactive
	}
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := ValidateAuthSessionWithTx(tx, actor); err != nil {
			return err
		}
		var operator, target User
		if err := tx.Select("role").First(&operator, actor.UserID).Error; err != nil {
			return err
		}
		if operator.Role != common.RoleRootUser {
			return ErrUserSessionInactive
		}
		if err := LockOAuthUser(tx, userID); err != nil {
			return err
		}
		if err := lockForUpdate(tx).Where("role = ?", common.RoleCommonUser).First(&target, userID).Error; err != nil {
			return err
		}
		if err := validateOAuthDerivedTokenStore(tx, time.Now().Unix()); err != nil {
			return err
		}
		token, source, err := oauthOwnerToken(tx, userID, tokenID)
		if err != nil {
			return err
		}
		if source != nil || token.DeletedAt.Valid {
			return gorm.ErrRecordNotFound
		}
		current, err := userViewToken(token, target.Group)
		if err != nil {
			return err
		}
		if current.Revision != revision || !allowed(target.Group, next) {
			return ErrUserViewConflict
		}
		previous = current.TokenRouting
		key = token.Key
		if err := token.SetAutoGroups(next.AutoGroups); err != nil {
			return err
		}
		// Never write a stale balance, status, secret or unrelated configuration.
		return tx.Model(&Token{}).Where("id = ? AND user_id = ?", tokenID, userID).Updates(map[string]any{"group": next.Group, "auto_groups": token.AutoGroups, "cross_group_retry": next.CrossGroupRetry}).Error
	})
	if err == nil {
		_ = invalidateTokenCacheForMutation(key)
	}
	return previous, err
}
