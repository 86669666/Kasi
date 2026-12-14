package service

import (
	"context"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/types"

	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestManagedWire(t *testing.T) {
	good := `{"model":"gpt-6-luna","messages":[{"role":"user","content":"Reply with OK."}],"stream":true,"stream_options":{"include_usage":true}}`
	_, err := managedMessages([]byte(good))
	require.NoError(t, err)
	for _, pair := range [][2]string{{"gpt-6-luna", "other"}, {"user", "tool"}, {"Reply with OK.", strings.Repeat("x", 25000)}, {`"content"`, `"tools":[],"content"`}, {`"stream":`, `"n":2,"stream":`}, {`"stream":`, `"stream":false,"stream":`}, {"true", "false"}} {
		_, err = managedMessages([]byte(strings.Replace(good, pair[0], pair[1], 1)))
		require.Error(t, err)
	}
}
func sampleQuote(group float64) managedQuote {
	const expr = `tier("base", p * 0.10 + c * 0.50 + cr * 0.01 + cc * 0.125)`
	return managedQuote{Model: managedModel, InputLimit: 2048, OutputLimit: 1024, Cap: 10000, Unit: 500000, Price: types.PriceData{GroupRatioInfo: types.GroupRatioInfo{GroupRatio: group}}, Tier: &billingexpr.BillingSnapshot{ExprVersion: 1, ExprString: expr, ExprHash: billingexpr.ExprHashString(expr), GroupRatio: group, QuotaPerUnit: 500000}}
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
