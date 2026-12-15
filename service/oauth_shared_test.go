package service

import (
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestMeteredMissingUsageStaysPending(t *testing.T) {
	for _, u := range []*dto.Usage{nil, {BillingUsage: &dto.BillingUsage{Estimated: true}, PromptTokens: 2, CompletionTokens: 1, TotalTokens: 3}, {PromptTokens: 2, CompletionTokens: 1, TotalTokens: 4}} {
		b := &personalCharge{native: &personalRelay{}, receipt: model.PersonalInferenceCharge{Amount: 100}}
		require.Error(t, b.settleNative(u))
		require.False(t, b.NeedsRefund())
	}
}
