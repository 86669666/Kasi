package service

import (
	"context"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relaytypes "github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/reasoning"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type sharedPeer func(*http.Request) (*http.Response, error)

func (f sharedPeer) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestSharedDispatch(t *testing.T) {
	t.Setenv("OAUTH_EXCLUSIVE_CHANNEL_ID", "")
	truncate(t)
	db := model.DB
	require.NoError(t, db.AutoMigrate(&model.Ability{}))
	ch := model.Channel{Id: 56, Type: constant.ChannelTypeOpenAI, Name: "shared", Status: common.ChannelStatusEnabled, Models: managedModel, Group: "default", Key: "sk-synthetic"}
	require.NoError(t, db.Create(&ch).Error)
	a := model.Ability{ChannelId: 56, Model: managedModel, Group: "default", Enabled: true}
	require.NoError(t, db.Create(&a).Error)
	t.Cleanup(func() { db.Delete(&a) })
	q := sampleQuote(1)
	require.NoError(t, q.bound())
	for _, tc := range []struct {
		mode            string
		calls           int
		refund, success bool
	}{
		{"success", 2, false, true}, {"reject", 2, true, false}, {"empty", 1, true, false}, {"denied", 1, true, false}, {"unknown", 1, false, false}, {"old", 1, false, false}, {"wrong", 1, false, false}, {"revoked", 1, true, false}, {"expired", 0, true, false}, {"swap_expired", 1, true, false}, {"short", 2, true, false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest("POST", "/", nil)
			ctx, cancel := context.WithTimeout(c.Request.Context(), time.Second*10)
			defer cancel()
			r := model.PersonalInferenceCharge{Ref: model.PersonalInferenceRef(tc.mode), Version: 1, UserID: 3, UserGroup: "default", ModelName: managedModel, Amount: q.Reserve, Metering: "quote", ChannelID: 55}
			b := &personalCharge{receipt: r}
			calls, settles := 0, 0
			short := time.Now().Unix() + 3
			peer := sharedPeer(func(req *http.Request) (*http.Response, error) {
				calls++
				require.Nil(t, req.GetBody)
				raw, err := io.ReadAll(req.Body)
				require.NoError(t, err)
				var env struct {
					Receipt, Quote   string
					Channel, Attempt int
					Until            int64
				}
				require.NoError(t, common.Unmarshal(raw, &env))
				require.Equal(t, r.Ref, env.Receipt)
				require.Equal(t, digestOAuth(r.Metering), env.Quote)
				require.Equal(t, 54+calls, env.Channel)
				require.Equal(t, calls, env.Attempt)
				if tc.mode == "short" {
					require.LessOrEqual(t, env.Until, short)
				}
				response := &http.Response{Header: http.Header{}, StatusCode: 409, Body: http.NoBody}
				if tc.mode == "success" && calls == 2 {
					frame, _ := common.Marshal(managedFrame{Done: true, Quote: env.Quote, Receipt: r.Ref, Usage: &managedTokens{59, 4, 0, 0, 0}, Total: 63})
					response.StatusCode = 200
					response.Body = io.NopCloser(strings.NewReader(`{"Text":"answer"}` + "\n" + string(frame) + "\n"))
				} else if tc.mode == "unknown" {
					response.StatusCode = 502
				} else if tc.mode != "old" {
					proof := digestOAuth(string(raw))
					if tc.mode == "wrong" {
						proof = "other"
					}
					outcome := "rejected"
					if tc.mode == "empty" || tc.mode == "denied" {
						outcome = tc.mode
					}
					response.Header.Set("X-Wallet-Proof", proof)
					response.Header.Set("X-Wallet-Outcome", outcome)
				}
				return response, nil
			})
			sendShared(peer, c, ctx, b, "payer", q, nil, "sk-first", time.Now().Unix()+60, func(_ model.PersonalInferenceCharge, id int, k string) (int64, error) {
				if tc.mode == "expired" || tc.mode == "swap_expired" && id == 56 {
					return time.Now().Unix(), nil
				}
				if tc.mode == "short" && id == 55 {
					return short, nil
				}
				if tc.mode == "revoked" && id == 56 {
					return 0, ErrOAuthInvalidToken
				}
				return -1, nil
			}, func(id int, u model.ManagedUsage) error {
				settles++
				require.Equal(t, 56, id)
				require.Equal(t, 4, u.Quota)
				return nil
			})
			if tc.mode == "swap_expired" {
				require.Equal(t, 56, b.receipt.ChannelID)
				require.EqualValues(t, 2, b.receipt.Version)
			}
			require.Equal(t, tc.calls, calls)
			require.Equal(t, tc.refund, b.NeedsRefund())
			require.Equal(t, tc.success, strings.Contains(w.Body.String(), "[DONE]"))
			if tc.success {
				require.Equal(t, 1, settles)
			} else {
				require.Zero(t, settles)
			}
		})
	}
}

func TestSharedKeyWire(t *testing.T) {
	m := managedPolicy{Native: true, Shared: true, Version: model.FlexibleMeterVersion, Limits: &ManagedLimits{Default: 4096, Max: 8192, Input: 32768, Efforts: []reasoning.Effort{reasoning.EffortNone}}}
	require.True(t, m.validRoute(""))
	require.False(t, m.validRoute("5"))
	m.Channel = 5
	require.False(t, m.validRoute(""))
	const base = `{"model":"gpt-6-luna","messages":[{"role":"user","content":"sample"}]`
	for _, more := range []string{`,"max_tokens":17}`, `,"max_completion_tokens":17,"stream":true}`} {
		r, stream, err := m.parseKeyChat([]byte(base+more), func(...*uint) bool { return false })
		require.NoError(t, err)
		require.Equal(t, uint(17), *r.Max)
		require.True(t, r.Stream && r.Options.Usage)
		require.Equal(t, strings.Contains(more, "stream"), stream)
	}
	for _, more := range []string{`,"max_tokens":17,"max_completion_tokens":1}`, `,"max_tokens":0}`, `,"n":2}`, `,"stream":true,"stream":false}`, `,"max_tokens":8193}`} {
		_, _, err := m.parseKeyChat([]byte(base+more), func(...*uint) bool { return false })
		require.Error(t, err)
	}
}

// The trusted installer owns token provenance. A raw SQLite fixture cannot
// establish it, even if the schema matches.
func TestSharedManualInstaller(t *testing.T) {
	if os.Getenv("NEWAPI_BOOTSTRAP_CLIENT") == "" || os.Getenv("NEWAPI_BOOTSTRAP_ENGINE") != "sqlite" {
		t.Skip("requires trusted SQLite installer")
	}
	db, _ := oauthBirthFixture(t)
	old, logs, kind := model.DB, model.LOG_DB, common.MainDatabaseType()
	defer func() {
		model.DB, model.LOG_DB = old, logs
		common.SetMainDatabaseType(kind)
		model.RefreshDatabaseColumns()
	}()
	model.DB, model.LOG_DB = db, db
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	model.RefreshDatabaseColumns()
	require.NoError(t, model.ValidateOAuthDerivedTokenStore(t.Context()))
	user := model.User{Username: "shared-fixture", Group: "default", Status: common.UserStatusEnabled, Role: common.RoleCommonUser, Quota: 9000}
	require.NoError(t, db.Create(&user).Error)
	token := model.Token{UserId: user.Id, Name: "personal-token", Key: strings.Repeat("s", 48), Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 5500}
	require.NoError(t, db.Create(&token).Error)
	for _, id := range []int{55, 56} {
		priority := int64(60 - id)
		ch := model.Channel{Id: id, Name: "shared", Type: constant.ChannelTypeOpenAI, Key: "sk-fixture", Group: user.Group, Models: managedModel, Status: common.ChannelStatusEnabled, Priority: &priority}
		require.NoError(t, db.Create(&ch).Error)
		require.NoError(t, db.Create(&model.Ability{ChannelId: id, Model: managedModel, Group: user.Group, Enabled: true}).Error)
	}
	ratios := ratio_setting.ModelRatio2JSONString()
	defer ratio_setting.UpdateModelRatioByJSONString(ratios)
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"gpt-6-luna":0.05}`))
	policy := &managedPolicy{Shared: true, Native: true, Version: model.FlexibleMeterVersion, Limits: &ManagedLimits{Default: 1024, Max: 8192, Input: 32768, Efforts: []reasoning.Effort{"none", "low"}}, Payers: map[string]managedPayer{strconv.Itoa(user.Id): {Username: user.Username, Group: user.Group}}}
	prior := SetCurrentOAuthProviderBridge(&OAuthProviderBridge{public: &OAuthPublic{managed: policy, personalMaxQuota: 4516}})
	defer SetCurrentOAuthProviderBridge(prior)
	resolve := func(_ *gin.Context, info *relaycommon.RelayInfo, _ int, _ *relaytypes.TokenCountMeta) (types.PriceData, error) {
		q := sampleQuote(1)
		info.TieredBillingSnapshot = q.Tier
		return q.Price, nil
	}
	for _, mode := range []string{"expired", "reject", "succeed", "disabled"} {
		deadline := time.Now().Unix() + 3
		require.NoError(t, db.Model(&token).Update("expired_time", deadline).Error)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6-luna","messages":[{"role":"user","content":"synthetic"}]}`))
		defer common.CleanupBodyStorage(c)
		info := &relaycommon.RelayInfo{RequestId: mode, UserId: user.Id, UserGroup: user.Group, UsingGroup: user.Group, TokenGroup: user.Group, TokenId: token.Id, TokenKey: token.Key, OriginModelName: managedModel}
		calls := 0
		peer := sharedPeer(func(req *http.Request) (*http.Response, error) {
			calls++
			raw, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.False(t, strings.Contains(string(raw), token.Key))
			var env struct {
				Channel, Attempt int
				Until            int64
				Receipt, Quote   string
			}
			require.NoError(t, common.Unmarshal(raw, &env))
			require.Equal(t, 54+calls, env.Channel)
			require.Equal(t, calls, env.Attempt)
			require.LessOrEqual(t, env.Until, deadline)
			if calls == 1 {
				updated := int64(-1)
				if mode == "expired" {
					updated = time.Now().Unix()
				}
				require.NoError(t, db.Model(&token).Update("expired_time", updated).Error)
			}
			resp := &http.Response{StatusCode: 409, Header: http.Header{}, Body: http.NoBody}
			if mode == "succeed" && calls == 2 {
				frame, err := common.Marshal(managedFrame{Done: true, Finish: "stop", Effort: "none", Receipt: env.Receipt, Quote: env.Quote, Usage: &managedTokens{59, 4, 0, 0, 0}, Total: 63})
				require.NoError(t, err)
				resp.StatusCode = 200
				resp.Body = io.NopCloser(strings.NewReader(`{"Text":"synthetic"}` + "\n" + string(frame) + "\n"))
			} else {
				resp.Header.Set("X-Wallet-Proof", digestOAuth(string(raw)))
				resp.Header.Set("X-Wallet-Outcome", "rejected")
			}
			return resp, nil
		})
		if mode == "disabled" {
			require.NoError(t, db.Model(&token).Update("status", common.TokenStatusDisabled).Error)
		}
		sharedKeyChat(c, info, -1, resolve, nil, peer)
		t.Logf("mode=%s status=%d calls=%d", mode, w.Code, calls)
		require.Equal(t, map[string]int{"expired": 403, "reject": 502, "succeed": 200, "disabled": 403}[mode], w.Code)
		if mode == "expired" {
			require.Equal(t, 1, calls)
		} else if mode == "disabled" {
			require.Zero(t, calls)
		} else {
			require.Equal(t, 2, calls)
		}
		var current model.User
		var fresh model.Token
		require.NoError(t, db.First(&current, user.Id).Error)
		require.NoError(t, db.First(&fresh, token.Id).Error)
		expected := 4
		if mode == "expired" || mode == "reject" {
			expected = 0
		}
		require.Equal(t, []int{9000 - expected, expected, 5500 - expected, expected}, []int{current.Quota, current.UsedQuota, fresh.RemainQuota, fresh.UsedQuota})
	}
	var entries []model.Log
	require.NoError(t, db.Where("token_id = ? AND type = ?", token.Id, model.LogTypeConsume).Find(&entries).Error)
	require.Len(t, entries, 1)
	require.Equal(t, 56, entries[0].ChannelId)
	require.Equal(t, 4, entries[0].Quota)
}
