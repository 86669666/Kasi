package service

import (
	"context"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/types"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/reasoning"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestManagedWire(t *testing.T) {
	good := `{"model":"gpt-6-luna","messages":[{"role":"user","content":"Reply with OK."}],"stream":true,"stream_options":{"include_usage":true}}`
	_, err := (managedPolicy{}).parse([]byte(good), managedModel, nil)
	require.NoError(t, err)
	for _, pair := range [][2]string{{"gpt-6-luna", "other"}, {"user", "tool"}, {"Reply with OK.", strings.Repeat("x", 25000)}, {`"content"`, `"tools":[],"content"`}, {`"stream":`, `"n":2,"stream":`}, {`"stream":`, `"stream":false,"stream":`}, {"true", "false"}} {
		_, err = (managedPolicy{}).parse([]byte(strings.Replace(good, pair[0], pair[1], 1)), managedModel, nil)
		require.Error(t, err)
	}
}
func sampleQuote(group float64) managedQuote {
	const expr = `tier("base", p * 0.10 + c * 0.50 + cr * 0.01 + cc * 0.125)`
	return managedQuote{Version: meterVersion, Model: managedModel, InputLimit: 2048, OutputLimit: 1024, Cap: 10000, Unit: 500000, Price: types.PriceData{GroupRatioInfo: types.GroupRatioInfo{GroupRatio: group}}, Tier: &billingexpr.BillingSnapshot{ExprVersion: 1, ExprString: expr, ExprHash: billingexpr.ExprHashString(expr), GroupRatio: group, QuotaPerUnit: 500000}}
}
func TestMeteredNativePricing(t *testing.T) {
	q := sampleQuote(1)
	require.NoError(t, q.bound())
	for _, v := range []struct {
		u    managedTokens
		cost int
	}{
		{managedTokens{59, 4, 0, 0, 0}, 4}, {managedTokens{1000, 100, 200, 80, 0}, 67}, {managedTokens{1000, 100, 800, 800, 0}, 79}, {managedTokens{1000, 100, 200, 80, 80}, 72}, {managedTokens{1, 1, 1, 0, 0}, 0}, {managedTokens{5, 1, 0, 0, 0}, 1},
	} {
		got, err := q.cost(v.u, nil)
		require.NoError(t, err)
		require.Equal(t, v.cost, got)
	}
	vip := sampleQuote(2)
	got, err := vip.cost(managedTokens{1000, 100, 200, 80, 0}, nil)
	require.NoError(t, err)
	require.Equal(t, 134, got)
	q.Cap = q.Reserve
	require.NoError(t, q.bound())
	q.Cap--
	require.Error(t, q.bound())
	for _, s := range []string{`tier("f",fixed(0.001))`, `p*c`, `p*1 + (false ? c*c : c)`, `p*-1`, `cr*0`} {
		require.False(t, linearTextPrice(s))
	}
	q.Tier = nil
	q.Cap = 10000
	q.Price.ModelRatio = 0.05
	q.Price.CompletionRatio = 5
	q.Price.CacheRatio = 0.10
	q.Price.CacheCreationRatio = 1.25
	q.Price.CacheCreation12hRatio = 2.5
	require.NoError(t, q.bound())
	for _, m := range []managedTokens{{59, 4, 0, 0, 0}, {1000, 100, 800, 800, 800}, {1, 1, 0, 0, 0}} {
		got, err = q.cost(m, nil)
		require.NoError(t, err)
		require.LessOrEqual(t, got, q.Reserve)
	}
	got, err = q.cost(managedTokens{59, 4, 0, 0, 0}, nil)
	require.NoError(t, err)
	require.Equal(t, 4, got)
}
func TestMeteredStream(t *testing.T) {
	truncate(t)
	db := model.DB
	require.NoError(t, db.AutoMigrate(&model.PersonalInferenceCharge{}, &model.QuotaData{}))
	t.Cleanup(func() { db.Exec("DELETE FROM personal_inference_charges"); db.Exec("DELETE FROM quota_data") })
	seedUser(t, 683, 0)
	q := sampleQuote(1)
	require.NoError(t, q.bound())
	frozen, _ := common.Marshal(q)
	for i, how := range []string{"missing", "duplicate", "invalid", "disconnect", "success"} {
		r := model.PersonalInferenceCharge{Ref: model.PersonalInferenceRef(how), Metering: string(frozen), UserID: 683, Amount: q.Reserve, ChannelID: 5, State: "metered", Version: 1, GrantRevision: 1, GrantRef: model.PersonalInferenceRef("grant"), UserGroup: "default", ModelName: managedModel}
		require.NoError(t, db.Create(&r).Error)
		b := &personalCharge{receipt: r}
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "/", nil)
		if how == "disconnect" {
			ctx, cancel := context.WithCancel(c.Request.Context())
			cancel()
			c.Request = c.Request.WithContext(ctx)
		}
		frame := managedFrame{Done: true, Quote: digestOAuth(r.Metering), Receipt: r.Ref, Usage: &managedTokens{59, 4, 0, 0, 0}, Total: 63}
		if how == "invalid" {
			frame.Usage.Read = 60
		}
		data, _ := common.Marshal(frame)
		raw := `{"Text":"answer"}` + "\n"
		if how != "missing" {
			raw += string(data) + "\n"
		}
		if how == "duplicate" {
			raw += string(data) + "\n"
		}
		require.Equal(t, i >= 3, emitManaged(c, b, "test", q, strings.NewReader(raw)))
		b.Refund(c)
		var logs []model.Log
		require.NoError(t, db.Where("user_id = ?", 683).Find(&logs).Error)
		require.Len(t, logs, max(0, i-2))
		require.Equal(t, max(0, i-2)*(q.Reserve-4), getUserQuota(t, 683))
		require.Equal(t, how == "success", strings.Contains(w.Body.String(), "[DONE]"))
		if how == "success" {
			require.Contains(t, w.Body.String(), `"choices":[]`)
			require.Contains(t, w.Body.String(), `"prompt_tokens":59`)
		}
	}
}

func TestFlexibleBudget(t *testing.T) {
	for _, tc := range []struct{ input, requested, available int }{
		{2048, 4096, 4516}, {32768, 4096, 4516}, {2048, 8192, 4516}, {2048, 4096, 400}, {32768, 4096, 1},
	} {
		q := sampleQuote(1)
		q.Cap = 4516
		q.InputLimit = tc.input
		q.OutputLimit = tc.requested
		err := q.fit(tc.available)
		if tc.available == 1 {
			require.ErrorIs(t, err, errChatBudget)
			continue
		}
		require.NoError(t, err)
		require.LessOrEqual(t, q.Reserve, tc.available)
		require.Positive(t, q.OutputLimit)
		require.LessOrEqual(t, q.OutputLimit, tc.requested)
		require.LessOrEqual(t, q.InputLimit*135+q.OutputLimit*500, 4935680)
		if q.OutputLimit < tc.requested {
			next := q
			next.OutputLimit++
			if next.InputLimit*135+next.OutputLimit*500 <= 4935680 {
				if next.bound() == nil {
					require.Greater(t, next.Reserve, tc.available)
				}
			}
		}
		if tc.input == 2048 && tc.available == 4516 {
			require.Equal(t, tc.requested, q.OutputLimit)
		}
		t.Log(tc, q.OutputLimit, q.Reserve)
	}
}

func TestFlexiblePolicy(t *testing.T) {
	old := managedPolicy{Version: meterVersion, Channel: 5, Payers: map[string]managedPayer{}}
	wire, err := common.Marshal(old)
	require.NoError(t, err)
	require.Equal(t, `{"Version":"text-tokens-v2","Channel":5,"Payers":{}}`, string(wire))
	m := old
	m.Limits = &ManagedLimits{Default: 4096, Max: 8192, Input: 32768}
	require.False(t, m.validVersion())
	m.Version = model.FlexibleMeterVersion
	require.True(t, m.validVersion())
	req := managedRequest{Stream: true, Model: managedModel}
	req.Options.Usage = true
	for range 65 {
		req.Messages = append(req.Messages, managedMessage{"user", strings.Repeat("x", 360)})
	}
	data, _ := common.Marshal(req)
	require.Greater(t, len(data), 24576)
	_, err = old.parse(data, managedModel, nil)
	require.Error(t, err)
	_, err = m.parse(data, managedModel, nil)
	require.NoError(t, err)
	for _, invalid := range []string{`null`, `0`, `8193`, `-1`, `true`, `1.2`, `18446744073709551616`, `1,"max_completion_tokens":2`, `1,"MAX_COMPLETION_TOKENS":1`} {
		body := append([]byte(`{"max_completion_tokens":`+invalid+","), data[1:]...)
		_, err = m.parse(body, managedModel, func(...*uint) bool { return false })
		require.Error(t, err, invalid)
	}
	req.Messages = []managedMessage{{"user", strings.Repeat("<", 6000)}}
	_, err = freezeManaged(nil, &model.UserBase{}, req, 4516, &m, nil)
	require.ErrorIs(t, err, errChatInput)
}

func TestFlexibleFinish(t *testing.T) {
	truncate(t)
	db := model.DB
	require.NoError(t, db.AutoMigrate(&model.PersonalInferenceCharge{}, &model.QuotaData{}))
	t.Cleanup(func() { db.Exec("DELETE FROM personal_inference_charges"); db.Exec("DELETE FROM quota_data") })
	seedUser(t, 683, 0)
	q := sampleQuote(1)
	q.Version = model.FlexibleMeterVersion
	q.OutputLimit = 4096
	q.Effort = "high"
	require.NoError(t, q.fit(4516))
	frozen, _ := common.Marshal(q)
	for _, reason := range []string{"", "invalid", "mismatch", "length", "stop"} {
		r := model.PersonalInferenceCharge{Ref: model.PersonalInferenceRef("flex" + reason), Metering: string(frozen), UserID: 683, Amount: q.Reserve, ChannelID: 5, State: "metered", Version: 1, GrantRevision: 1, GrantRef: model.PersonalInferenceRef("grant"), UserGroup: "default", ModelName: q.Model}
		require.NoError(t, db.Create(&r).Error)
		b := &personalCharge{receipt: r}
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "/", nil)
		frame := managedFrame{Done: true, Finish: reason, Quote: digestOAuth(r.Metering), Receipt: r.Ref, Usage: &managedTokens{1000, 4096, 0, 0, 0}, Total: 5096}
		frame.Effort = q.Effort
		if reason == "mismatch" {
			frame.Finish = "stop"
			frame.Effort = "low"
		}
		data, _ := common.Marshal(frame)
		ok := emitManaged(c, b, "test", q, strings.NewReader("{\"Text\":\"answer\"}\n"+string(data)+"\n"))
		if reason == "length" || reason == "stop" {
			require.True(t, ok)
			require.Contains(t, w.Body.String(), `"finish_reason":"`+reason+`"`)
			require.Contains(t, w.Body.String(), `"completion_tokens":4096`)
		} else {
			require.False(t, ok)
			require.NotContains(t, w.Body.String(), "[DONE]")
		}
	}
	require.Equal(t, 2*(q.Reserve-1074), getUserQuota(t, 683))
}

func TestManagedReasoning(t *testing.T) {
	m := managedPolicy{Version: model.FlexibleMeterVersion, Limits: &ManagedLimits{Default: 4096, Max: 8192, Input: 32768}}
	previous, _ := common.Marshal(m)
	require.NotContains(t, string(previous), "reasoning")
	parse := func(field string) (managedRequest, error) {
		return m.parse([]byte(`{`+field+`"model":"gpt-6-luna","messages":[{"role":"user","content":"x"}],"stream":true,"stream_options":{"include_usage":true}}`), managedModel, nil)
	}
	_, err := parse(`"reasoning_effort":"high",`)
	require.Error(t, err)
	for _, values := range [][]reasoning.Effort{{"high"}, {"none", "minimal"}, {"none", "max", "low"}, {"none", "low", "low"}, {"none", "HIGH"}} {
		m.Limits.Efforts = values
		require.False(t, m.validVersion())
	}
	m.Limits.Efforts = []reasoning.Effort{"none", "low", "high", "max"}
	require.True(t, m.validVersion())
	for _, bad := range []string{`"medium"`, `"HIGH"`, `"high "`, `""`, `"minimal"`, `null`, `true`, `1`, `"high","reasoning_effort":"low"`} {
		_, err = parse(`"reasoning_effort":` + bad + ",")
		require.Error(t, err, bad)
	}
	_, err = parse(`"Reasoning_Effort":"high",`)
	require.Error(t, err)
	for field, want := range map[string]reasoning.Effort{"": "none", `"reasoning_effort":"low",`: "low", `"reasoning_effort":"max",`: "max"} {
		req, err := parse(field)
		require.NoError(t, err)
		if field == "" {
			require.Nil(t, req.Effort)
		} else {
			require.Equal(t, want, *req.Effort)
		}
	}
}

func TestNativeWalletCatalogue(t *testing.T) {
	ids, err := readWalletModels(strings.NewReader(`["gpt-6-luna"]`))
	require.NoError(t, err)
	require.Equal(t, []string{"gpt-6-luna"}, ids)
	for _, bad := range []string{`null`, `["sk-test"]`, `["/redirect"]`, `{"data":[]}`, `["a"]` + strings.Repeat(" ", 1<<20)} {
		_, err = readWalletModels(strings.NewReader(bad))
		require.Error(t, err)
	}
	legacy, err := common.Marshal(managedPolicy{})
	require.NoError(t, err)
	require.NotContains(t, string(legacy), "Native")
}

func TestNativeGroupChat(t *testing.T) {
	m := managedPolicy{GroupModels: true, Shared: true, Native: true, Version: model.FlexibleMeterVersion, Limits: &ManagedLimits{Default: 4096, Max: 8192, Input: 32768, Efforts: []reasoning.Effort{"none"}}}
	require.True(t, m.allowedUser(27, "new-user", "vip"))
	require.False(t, m.allowedUser(27, "new-user", ""))
	require.False(t, (&managedPolicy{Shared: true, Native: true}).allowedUser(27, "new-user", "vip"))
	for _, id := range []string{"gpt-image-2.6-sunburst", "text-embedding-3-small", "whisper-1", "gpt-audio", "sora-2", "o3-pro", ""} {
		require.False(t, chatModel(id, model.ModelCapabilityMetadata{}), id)
	}
	require.True(t, chatModel("gpt-6.1-terra", model.ModelCapabilityMetadata{}))
	require.False(t, chatModel("new-model", model.ModelCapabilityMetadata{OutputModalities: &[]string{"image"}}))
	r, _, err := m.parseKeyChat([]byte(`{"model":"gpt-6.1-terra","messages":[{"role":"user","content":"hi"}]}`), nil)
	require.NoError(t, err)
	require.Equal(t, "gpt-6.1-terra", r.Model)
	// A discounted wallet must not increase the pre-discount provider budget.
	for _, ratio := range []float64{1, 0.25, 2} {
		q := sampleQuote(ratio)
		q.Cap = model.GroupWalletMax
		q.OutputLimit = 8192
		q.Tier.ExprString = `tier("base", p * 8 + c * 40 + cr * 0.4 + cc * 10)`
		q.Tier.ExprHash = billingexpr.ExprHashString(q.Tier.ExprString)
		if ratio == 2 {
			q.InputLimit = 1024
		}
		require.NoError(t, q.fitBudget(100000, true))
		require.Positive(t, q.OutputLimit)
		require.Less(t, q.OutputLimit, 8192)
		require.LessOrEqual(t, q.Reserve, model.GroupWalletMax)
		require.Positive(t, q.ProviderNano)
		require.LessOrEqual(t, q.ProviderNano, int64(model.GroupProviderMaxNano))
		require.GreaterOrEqual(t, q.ProviderNano, int64(8000*q.InputLimit+40000*q.OutputLimit))
	}
}
