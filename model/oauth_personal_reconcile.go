package model

import (
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// This proof is installer-owned. Never auto-migrate it in the gateway.
type personalResolution struct {
	Ref        string `gorm:"type:char(64);primaryKey"`
	Decision   string `gorm:"type:char(64);not null"`
	Evidence   string `gorm:"type:char(64);not null"`
	ApprovedBy string `gorm:"size:64;not null"`
	ExecutedBy string `gorm:"size:64;not null"`
	Outcome    string `gorm:"size:16;not null"`
	CreatedAt  int64
}

type personalDeliveryEvidence struct {
	Seal        string `json:"database_seal"`
	Ref         string `json:"ref"`
	Fingerprint string `json:"fingerprint"`
	Reserve     int    `json:"reserve"`
	Version     int64  `json:"version"`
	Delivery    string `json:"delivery"`
	Drained     bool   `json:"writes_drained"`
	Source      string `json:"source_sha256"`
	Gateway     string `json:"gateway_role"`
}

func personalDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (row PersonalInferenceCharge) fingerprint() (string, error) {
	data, err := common.Marshal([]any{"personal-inference/v1", row.Ref, row.UserID, row.Amount, row.GrantRef, row.GrantRevision, row.UserGroup, row.ModelName, row.ChannelID, row.CreatedAt})
	if err != nil {
		return "", err
	}
	return personalDigest(data), nil
}

func personalDecision(a oauthTextCancellationApproval, evidence []byte, seal, gateway string) (personalResolution, error) {
	var e personalDeliveryEvidence
	var proof personalResolution
	fields, err := common.DecodeRawJSONObject(evidence)
	if err != nil || len(fields) != 9 || common.Unmarshal(evidence, &e) != nil || !e.Drained || e.Gateway == "" || e.Gateway != gateway ||
		!oauthDerivedDigest(e.Source) || personalDigest(evidence) != a.EvidenceDigest || a.DatabaseSeal != seal || e.Seal != seal ||
		e.Ref != a.Ref || e.Fingerprint != a.Fingerprint || e.Version != a.Version || e.Reserve != a.Reserve || !a.validFields() {
		return proof, ErrPersonalChargeConflict
	}
	switch {
	case a.Action == "personal_refund" && e.Delivery == "not_delivered":
		proof.Outcome = personalRefunded
	case a.Action == "personal_settle" && e.Delivery == "delivered":
		proof.Outcome = personalSettled
	default:
		return proof, ErrPersonalChargeConflict
	}
	raw, err := common.Marshal(a)
	if err != nil {
		return proof, err
	}
	proof.Ref, proof.Decision, proof.Evidence = a.Ref, personalDigest(raw), a.EvidenceDigest
	proof.ApprovedBy, proof.ExecutedBy = a.ApprovedBy, a.ExecutedBy
	return proof, nil
}

// Offline only. The caller validates the installation and approval custody
// inside a transaction on the sealed database before calling this operation.
func resolvePersonalCharge(tx *gorm.DB, a oauthTextCancellationApproval, evidence []byte, seal, gateway string) error {
	proof, err := personalDecision(a, evidence, seal, gateway)
	if err != nil {
		return err
	}
	var seed PersonalInferenceCharge
	if err := tx.Select("user_id").Where("ref = ?", a.Ref).Take(&seed).Error; err != nil {
		return err
	}
	if err := LockOAuthUser(tx, seed.UserID); err != nil {
		return err
	}
	var payer User
	if err := tx.Select("id").First(&payer, seed.UserID).Error; err != nil {
		return err
	}
	var row PersonalInferenceCharge
	if err := lockForUpdate(tx).Where("ref = ?", a.Ref).Take(&row).Error; err != nil {
		return err
	}
	fp, err := row.fingerprint()
	if err != nil || row.UserID != payer.Id || fp != a.Fingerprint || row.Amount != a.Reserve || row.Ref != a.Ref {
		return ErrPersonalChargeConflict
	}
	var prior []personalResolution
	if err := lockForUpdate(tx).Where("ref = ?", a.Ref).Limit(2).Find(&prior).Error; err != nil {
		return err
	}
	if len(prior) > 0 {
		proof.CreatedAt = prior[0].CreatedAt
		if len(prior) != 1 || prior[0] != proof || row.State != proof.Outcome || row.Version != a.Version+1 {
			return ErrPersonalChargeConflict
		}
		return nil
	}
	if row.State != personalReserved || row.Version != a.Version || row.CreatedAt <= 0 || row.CreatedAt > time.Now().Add(-time.Hour).Unix() {
		return ErrPersonalChargeConflict
	}
	if err := row.applyOutcome(tx, proof.Outcome, 0); err != nil {
		return err
	}
	inserted := tx.Create(&proof)
	if inserted.Error != nil {
		return inserted.Error
	}
	if inserted.RowsAffected != 1 {
		return ErrPersonalChargeConflict
	}
	return nil
}
