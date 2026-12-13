package model

import (
	"crypto/sha256"
	"encoding/hex"
	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"time"
)

// OAuthTextPilot is an immutable deployment constraint, never an HTTP input.
// Only the dedicated single-user process installs it, before serving requests.
type OAuthTextPilot struct {
	ClientID   string `json:"client_id"`
	Issuer     string `json:"issuer"`
	UserID     int    `json:"user_id"`
	TokenID    int    `json:"token_id"`
	ChannelID  int    `json:"channel_id"`
	Ref        string `json:"ref"`
	PolicyHash string `json:"-"`
}

const PilotTextBody = `{"model":"gpt-6-luna","messages":[{"role":"user","content":"Reply with OK."}],"n":1,"max_completion_tokens":32,"stream":false}`
const PilotTextEndpoint = "https://vendor:8443/v1/chat/completions"

var textPilot *OAuthTextPilot

func InstallOAuthTextPilot(p OAuthTextPilot) error {
	if textPilot != nil || DB == nil || DB != LOG_DB || DB.Dialector.Name() != "postgres" || p.ClientID == "" || p.Issuer == "" || p.UserID < 1 || p.TokenID < 1 || p.ChannelID < 1 || !oauthDerivedDigest(p.Ref) || !oauthDerivedDigest(p.PolicyHash) {
		return ErrOAuthTextCharge
	}
	textPilot = &p
	return nil
}

func CurrentOAuthTextPilot() (OAuthTextPilot, bool) {
	if textPilot == nil {
		return OAuthTextPilot{}, false
	}
	return *textPilot, true
}

func (p OAuthTextPilot) matches(f OAuthTextFacts) bool {
	body := sha256.Sum256([]byte(PilotTextBody))
	route, err := common.Marshal([]any{"POST", PilotTextEndpoint, p.ChannelID, "gpt-6-luna"})
	hash := sha256.Sum256(route)
	return err == nil && f.UserID == p.UserID && f.TokenID == p.TokenID && f.PolicyHash == p.PolicyHash && f.Model == "gpt-6-luna" && f.ChannelID == p.ChannelID && f.BodyHash == hex.EncodeToString(body[:]) && f.RouteHash == hex.EncodeToString(hash[:]) && f.MaxCompletion == 32 && f.PromptEstimate == 1024 && f.ModelRatio == 0.05 && f.CompletionRatio == 5 && f.GroupRatio == 1 && f.CacheRatio == 0.1
}

// The receipt is already locked and not terminal. Failures roll back the
// wallet, token, counters and log together, leaving the claim for review.
func recordTextConsumption(tx *gorm.DB, u *User, t *Token, c *OAuthDerivedTextCharge, actual int, usage OAuthTextUsage) error {
	var f OAuthTextFacts
	if DB != LOG_DB || common.UnmarshalJsonStr(c.Facts, &f) != nil || actual <= 0 || actual > c.Reserve || u.UsedQuota < 0 || u.UsedQuota > common.MaxWalletQuota-actual || u.RequestCount < 0 || u.RequestCount >= 2147483647 {
		return ErrOAuthTextCharge
	}
	result := tx.Model(&User{}).Where("id = ?", u.Id).UpdateColumns(map[string]any{"used_quota": u.UsedQuota + actual, "request_count": u.RequestCount + 1})
	if result.Error != nil || result.RowsAffected != 1 {
		return ErrOAuthTextCharge
	}
	log := Log{CreatedAt: time.Now().Unix(), Type: LogTypeConsume, UserId: u.Id, Username: u.Username, Group: u.Group, TokenId: t.Id, TokenName: t.Name, RequestId: c.Ref, ModelName: f.Model, ChannelId: f.ChannelID, Quota: actual, PromptTokens: usage.Prompt, CompletionTokens: usage.Completion}
	result = tx.Create(&log)
	if result.Error != nil || result.RowsAffected != 1 {
		return ErrOAuthTextCharge
	}
	return nil
}
