package service

import (
	"math"
	"slices"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	relaytypes "github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/parser"
	"github.com/gin-gonic/gin"
)

const meterVersion = "text-tokens-v2"
const managedOutputLimit = 1024

type ManagedPriceResolver func(*gin.Context, *relaycommon.RelayInfo, int, *relaytypes.TokenCountMeta) (types.PriceData, error)

// Only nonnegative linear terms have a provable bound over the supported
// usage dimensions. Inspect the source tree before expression optimization.
func linearTextPrice(src string) bool {
	version, body := billingexpr.ParseExprVersion(src)
	if version != 1 || len(src) > 4096 {
		return false
	}
	tree, err := parser.Parse(body)
	if err != nil {
		return false
	}
	root := tree.Node
	if call, ok := root.(*ast.CallNode); ok {
		name, ok := call.Callee.(*ast.IdentifierNode)
		if !ok || name.Value != "tier" || len(call.Arguments) != 2 {
			return false
		}
		if _, ok := call.Arguments[0].(*ast.StringNode); !ok {
			return false
		}
		root = call.Arguments[1]
	}
	positive := false
	var valid func(ast.Node) bool
	valid = func(n ast.Node) bool {
		b, ok := n.(*ast.BinaryNode)
		if !ok {
			return false
		}
		if b.Operator == "+" {
			return valid(b.Left) && valid(b.Right)
		}
		if b.Operator != "*" {
			return false
		}
		key, val := b.Left, b.Right
		if _, ok := key.(*ast.IdentifierNode); !ok {
			key, val = val, key
		}
		v, ok := key.(*ast.IdentifierNode)
		if !ok || !slices.Contains([]string{"p", "c", "cr", "cc"}, v.Value) {
			return false
		}
		var rate float64
		switch a := val.(type) {
		case *ast.IntegerNode:
			rate = float64(a.Value)
		case *ast.FloatNode:
			rate = a.Value
		default:
			return false
		}
		positive = positive || rate > 0
		return rate >= 0 && rate <= math.MaxFloat64
	}
	return valid(root) && positive
}

func meteredTariff(group, name string) bool {
	ratio, ok := ratio_setting.GetGroupGroupRatio(group, group)
	if !ok {
		ratio = ratio_setting.GetGroupRatioCopy()[group]
	}
	if !(ratio > 0 && ratio <= math.MaxFloat64 && common.QuotaPerUnit > 0 && common.QuotaPerUnit <= math.MaxFloat64) {
		return false
	}
	switch billing_setting.GetBillingMode(name) {
	case billing_setting.BillingModeTieredExpr:
		src, ok := billing_setting.GetBillingExpr(name)
		return ok && linearTextPrice(src)
	case billing_setting.BillingModeRatio:
		_, fixed := ratio_setting.GetModelPrice(name, false)
		return !fixed && ratio_setting.HasConfiguredModelRatio(name)
	}
	return false
}

type managedQuote struct {
	ProviderNano                          int64                `json:",omitempty"`
	Manual                                *model.ManualFunding `json:",omitempty"`
	Shared                                bool                 `json:",omitempty"`
	Effort                                string               `json:",omitempty"`
	Version, Model, Group, RequestHash    string
	InputLimit, OutputLimit, Cap, Reserve int
	Unit                                  float64
	Price                                 types.PriceData
	Tier                                  *billingexpr.BillingSnapshot `json:",omitempty"`
}

func freezeManaged(c *gin.Context, u *model.UserBase, req managedRequest, cap int, policy *managedPolicy, resolve ManagedPriceResolver) (managedQuote, error) {
	var q managedQuote
	messages := req.Messages
	encoded, err := common.Marshal(messages)
	if err != nil {
		return q, err
	}
	// One UTF-8 byte per input token plus a framing allowance. The socket
	// service checks the actual serialized envelope against the same bound.
	maxInput := len(encoded) + 1024 + 32*len(messages)
	output := managedOutputLimit
	if l := policy.Limits; l != nil {
		if maxInput > l.Input {
			return q, errChatInput
		}
		output = l.Default
		if req.Max != nil {
			output = int(*req.Max)
		}
		encoded, err = common.Marshal(req)
		if err != nil {
			return q, err
		}
	}
	if maxInput > 32768 {
		return q, ErrOAuthInsufficientScope
	}
	if _, ok := c.Get("auto_group"); ok {
		return q, ErrOAuthInsufficientScope
	}
	info := &relaycommon.RelayInfo{UserId: u.Id, UserGroup: u.Group, UsingGroup: u.Group, OriginModelName: req.Model, RelayFormat: relaytypes.RelayFormatOpenAI, StartTime: time.Now(), BillingRequestInput: &billingexpr.RequestInput{}}
	err = model.WithManagedPricing(func() error {
		if !meteredTariff(u.Group, req.Model) {
			return ErrOAuthInsufficientScope
		}
		price, e := resolve(c, info, maxInput, &relaytypes.TokenCountMeta{})
		if e != nil || info.GetBillingModelName() != req.Model || info.UsingGroup != u.Group || price.UsePrice || price.FreeModel || info.QuotaClamp != nil || len(price.OtherRatios()) != 0 {
			return ErrOAuthInsufficientScope
		}
		q = managedQuote{Shared: policy.Shared, Version: policy.Version, Model: req.Model, Group: u.Group, RequestHash: digestOAuth(string(encoded)), InputLimit: maxInput, OutputLimit: output, Cap: cap, Unit: common.QuotaPerUnit, Price: price, Tier: info.TieredBillingSnapshot}
		if policy.Limits != nil && len(policy.Limits.Efforts) > 0 {
			q.Effort = string(policy.Limits.Efforts[0])
			if req.Effort != nil {
				q.Effort = string(*req.Effort)
			}
		}
		return nil
	})
	if err != nil {
		return q, err
	}
	if policy.Limits != nil {
		err = q.fitBudget(u.Quota, policy.GroupModels)
		return q, err
	}
	err = q.bound()
	return q, err
}

// The native catalogue uses the un-discounted tariff for supplier budgeting.
// Only a budget miss permits searching lower. Arithmetic or tariff failures
// invalidate the entire quote. The wallet is checked again under lock.
func (q *managedQuote) fit(wallet int) error { return q.fitBudget(wallet, false) }

func (q *managedQuote) fitBudget(wallet int, groupModels bool) error {
	if q.InputLimit < 1 || q.InputLimit > 32768 || q.OutputLimit < 1 || q.OutputLimit > model.ManagedMaxOutput {
		return ErrOAuthInsufficientScope
	}
	upper := min(q.OutputLimit, model.ManagedOutputCeiling(q.InputLimit))
	limit := 4516
	if groupModels {
		upper = q.OutputLimit
		limit = model.GroupWalletMax
	}
	low := 1
	var best managedQuote
	for low <= upper {
		candidate := *q
		candidate.OutputLimit = low + (upper-low)/2
		err := candidate.bound()
		if err != nil && err != errChatBudget {
			return err
		}
		if err == nil && groupModels {
			// Restore the pre-discount price and round up by one wallet quantum.
			// The supplier independently enforces the per-call and rolling caps.
			nano := math.Ceil((float64(candidate.Reserve) + 1) * 1e9 / candidate.Unit / candidate.Price.GroupRatioInfo.GroupRatio)
			if !(nano > 0 && nano <= model.GroupProviderMaxNano) {
				err = errChatBudget
			} else {
				candidate.ProviderNano = int64(nano)
			}
		}
		if err == errChatBudget || candidate.Reserve > min(wallet, limit) {
			upper = candidate.OutputLimit - 1
		} else {
			best = candidate
			low = candidate.OutputLimit + 1
		}
	}
	if best.OutputLimit == 0 {
		return errChatBudget
	}
	*q = best
	return nil
}

// Cache reads and writes can overlap. Evaluate all vertices of the read
// interval and short/long write triangle with the native billing engine.
// Each cost is a sum of nonnegative linear terms and clamped remainders.
func (q *managedQuote) bound() error {
	p := q.Price
	for _, v := range []float64{p.GroupRatioInfo.GroupRatio, p.ModelRatio, p.CacheRatio, p.CacheCreationRatio, p.CacheCreation12hRatio, p.CompletionRatio} {
		if !(v >= 0 && v <= math.MaxFloat64) {
			return ErrOAuthInsufficientScope
		}
	}
	if p.GroupRatioInfo.GroupRatio <= 0 || (q.Tier == nil && p.ModelRatio <= 0) || (q.Tier != nil && (!linearTextPrice(q.Tier.ExprString) || q.Tier.ExprHash != billingexpr.ExprHashString(q.Tier.ExprString) || q.Tier.GroupRatio != p.GroupRatioInfo.GroupRatio || q.Tier.QuotaPerUnit != q.Unit)) {
		return ErrOAuthInsufficientScope
	}
	high := max(p.QuotaToPreConsume, 1)
	for _, read := range []int{0, q.InputLimit} {
		for _, write := range []int{0, q.InputLimit} {
			for _, long := range []int{0, write} {
				usage := managedTokens{Input: q.InputLimit, Output: q.OutputLimit, Read: read, Write: write, Long: long}
				a, err := q.cost(usage, nil)
				if err != nil {
					return err
				}
				high = max(high, a)
				if write == 0 {
					break
				}
			}
		}
	}
	if high >= common.MaxQuota {
		return ErrOAuthInsufficientScope
	}
	if high > q.Cap {
		return errChatBudget
	}

	q.Reserve = high
	return nil
}

type managedTokens struct{ Input, Output, Read, Write, Long int }

func (q managedQuote) cost(t managedTokens, log *model.LogOther) (int, error) {
	if t.Input < 1 || t.Input > q.InputLimit || t.Output < 1 || t.Output > q.OutputLimit || t.Read < 0 || t.Read > t.Input || t.Write < 0 || t.Write > t.Input || t.Long < 0 || t.Long > t.Write {
		return 0, ErrOAuthInsufficientScope
	}
	u := dto.Usage{PromptTokens: t.Input, CompletionTokens: t.Output, TotalTokens: t.Input + t.Output}
	u.PromptTokensDetails = dto.InputTokenDetails{CachedTokens: t.Read, CacheWriteTokens: t.Write, CacheWriteTokensDetails: &dto.CacheWriteTokenDetails{TTL30mTokens: t.Write - t.Long, TTL12hTokens: t.Long}}
	info := &relaycommon.RelayInfo{OriginModelName: q.Model, RelayFormat: relaytypes.RelayFormatOpenAI, StartTime: time.Now(), PriceData: q.Price, TieredBillingSnapshot: q.Tier}
	if log != nil {
		log.MergePublic(map[string]any{"group_ratio": q.Price.GroupRatioInfo.GroupRatio, "cache_tokens": t.Read, "cache_creation_tokens": t.Write, "cache_creation_tokens_12h": t.Long})
	}
	if s := q.Tier; s != nil {
		args := BuildTieredTokenParams(&u, false, billingexpr.UsedVarsByHash(s.ExprString, s.ExprHash))
		result, err := billingexpr.ComputeTieredQuota(s, args)
		if err != nil || result.Clamp != nil || result.BillingUnit != billingexpr.BillingUnitToken || result.ActualQuotaAfterGroup < 0 {
			return 0, ErrOAuthInsufficientScope
		}
		InjectTieredBillingInfo(log, info, &result)
		return result.ActualQuotaAfterGroup, nil
	}
	summary := calculateTextQuotaSummary(&gin.Context{}, info, &u)
	if info.QuotaClamp != nil || summary.Quota < 0 {
		return 0, ErrOAuthInsufficientScope
	}
	if log != nil {
		log.MergePublic(map[string]any{"model_ratio": summary.ModelRatio, "completion_ratio": summary.CompletionRatio, "cache_ratio": summary.CacheRatio, "cache_creation_ratio": summary.CacheCreationRatio, "cache_creation_ratio_12h": summary.CacheCreationRatio12h})
	}
	return summary.Quota, nil
}

// The private peer normalizes missing provider cache fields to explicit
// zeroes. An incomplete record on this hop must never look like uncached use.
func (t *managedTokens) UnmarshalJSON(raw []byte) error {
	type plain managedTokens
	if common.ValidateJSONObjectFields(raw, []string{"Input", "Output", "Read", "Write", "Long"}, nil) != nil {
		return ErrOAuthInsufficientScope
	}
	return common.UnmarshalStrictObject(raw, (*plain)(t))
}
