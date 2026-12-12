package service

import (
	"context"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
)

// PersonalRefundHandler serves historical liabilities even when OAuth or
// asynchronous model jobs are disabled. The system task runner is master-only.
type PersonalRefundHandler struct{ scan model.PersonalRecoveryScan }

func (h *PersonalRefundHandler) Type() string            { return "oauth_personal_refund" }
func (h *PersonalRefundHandler) Interval() time.Duration { return 15 * time.Second }
func (h *PersonalRefundHandler) NewPayload() any         { return nil }
func (h *PersonalRefundHandler) Enabled() bool {
	if model.DB == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	due, err := model.PersonalChargeRecoveryDue(ctx)
	if err != nil {
		common.SysError(common.LogText("OAuth wallet recovery lookup failed"))
	}
	return due
}

func (h *PersonalRefundHandler) Run(ctx context.Context, task *model.SystemTask, runnerID string) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	result, err := h.scan.Run(ctx)
	status, code := model.SystemTaskStatusSucceeded, ""
	if err != nil || result.Deferred > 0 {
		status, code = model.SystemTaskStatusFailed, "oauth_personal_refund_incomplete"
	}
	if err := model.FinishSystemTask(task.TaskID, runnerID, status, result, code); err != nil {
		common.SysError(common.LogText("OAuth wallet recovery result could not be persisted"))
	}
}
