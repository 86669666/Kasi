package router

import (
	"fmt"
	"maps"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/stretchr/testify/require"
)

func TestRootUserView(t *testing.T) {
	c := newOrganizationLifecycleClient(t)
	owner := c.users["member"].Id
	path := fmt.Sprintf("/api/user-view/%d", owner)
	require.NoError(t, c.db.Model(&model.User{}).Where("id = ?", c.users["admin"].Id).UpdateColumn("role", common.RoleAdminUser).Error)
	for _, name := range []string{"member", "admin"} {
		for _, suffix := range []string{"/tokens", "/logs"} {
			status, _, _ := c.json(t, "GET", path+suffix, name, nil, "")
			require.Equal(t, 403, status)
		}
	}
	suffix, err := common.GenerateRandomCharsKey(43)
	require.NoError(t, err)
	pat := model.AccessTokenPrefix + suffix
	row := &model.UserAccessToken{Name: "view", TokenHash: model.AccessTokenFingerprint(pat), TokenHint: model.AccessTokenHint(pat)}
	require.NoError(t, row.SetScopes([]string{"*"}))
	require.NoError(t, model.CreateUserAccessToken(c.users["root"].Id, row, service.AccessTokenMaxPerUser))
	status, _, _ := c.json(t, "GET", path+"/logs", pat, nil, "")
	require.Equal(t, 403, status)
	status, _, _ = c.json(t, "GET", fmt.Sprintf("/api/user-view/%d/logs", c.users["admin"].Id), "root", nil, "")
	require.Equal(t, 404, status)
	status, _, _ = c.request(t, "GET", path+"/logs", "root", "", http.Header{"X-Organization-Id": {fmt.Sprint(c.orgA)}})
	require.NotEqual(t, 200, status)
	for _, id := range []int{owner, c.users["foreign"].Id} {
		require.NoError(t, model.LOG_DB.Create(&model.Log{UserId: id, Type: model.LogTypeConsume, CreatedAt: time.Now().Unix(), ModelName: "loxi-fast", PromptTokens: 2000, CompletionTokens: 4, Quota: 11, Content: "private", Ip: "192.0.2.1", Other: `{"cache_tokens":2000,"cache_read_reported":true,"billing_source":"wallet","admin_info":{"private":true},"request_path":"private"}`}).Error)
	}
	status, _, resp := c.json(t, "GET", path+"/logs?username=foreign", "root", nil, "")
	require.Equal(t, 200, status)
	logs := resp["data"].(map[string]any)["items"].([]any)
	require.Len(t, logs, 1)
	log := logs[0].(map[string]any)
	require.EqualValues(t, owner, log["user_id"])
	require.EqualValues(t, 11, log["quota"])
	require.NotContains(t, log, "ip")
	require.Empty(t, log["content"])
	require.JSONEq(t, `{"cache_tokens":2000,"cache_read_reported":true,"billing_source":"wallet"}`, log["other"].(string))
	if os.Getenv("NEWAPI_BOOTSTRAP_CLIENT") == "" {
		status, _, _ = c.json(t, "GET", path+"/tokens", "root", nil, "")
		require.Equal(t, 503, status, "unverified key provenance must not allow editing")
		return
	}
	original := setting.UserUsableGroups2JSONString()
	ratios := ratio_setting.GroupRatio2JSONString()
	t.Cleanup(func() {
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(original))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(ratios))
	})
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","vip":"VIP","auto":"Auto"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"vip":2,"restricted":4}`))
	key, err := common.GenerateKey()
	require.NoError(t, err)
	token := model.Token{UserId: owner, Name: "manual", Key: key, Status: common.TokenStatusEnabled, RemainQuota: 100, UsedQuota: 23, ExpiredTime: -1, Group: "default"}
	require.NoError(t, c.db.Create(&token).Error)
	status, _, resp = c.json(t, "GET", path+"/tokens", "root", nil, "")
	require.Equal(t, 200, status)
	items := resp["data"].(map[string]any)["items"].([]any)
	require.Len(t, items, 1)
	item := items[0].(map[string]any)
	require.NotContains(t, item, "key")
	require.True(t, item["masked"] == token.GetMaskedKey())
	op := map[string]any{"user_id": owner, "token_id": token.Id, "revision": item["revision"], "group": "auto", "auto_groups": []string{"vip", "default"}, "cross_group_retry": true}
	proof := func(body map[string]any) string {
		status, _, res := c.json(t, "POST", "/api/verify", "root", map[string]any{"method": "password", "scope": service.VerificationScopeUserRouting, "context": body, "password": c.passwords["root"]}, "")
		require.Equal(t, 200, status)
		return res["data"].(map[string]any)["proof_token"].(string)
	}
	update := fmt.Sprintf("%s/tokens/%d", path, token.Id)
	ticket := proof(op)
	bad := maps.Clone(op)
	bad["auto_groups"] = []string{"restricted"}
	status, _, _ = c.json(t, "PUT", update, "root", bad, ticket)
	require.Equal(t, 400, status)
	bad["auto_groups"] = []string{"default", "vip"}
	status, _, _ = c.json(t, "PUT", update, "root", bad, ticket)
	require.NotEqual(t, 200, status)
	status, _, _ = c.json(t, "PUT", update, "root", op, "")
	require.NotEqual(t, 200, status)
	require.NoError(t, c.db.Model(&token).UpdateColumn("remain_quota", 89).Error)
	status, _, _ = c.json(t, "PUT", update, "root", op, ticket)
	require.Equal(t, 200, status)
	status, _, _ = c.json(t, "PUT", update, "root", op, ticket)
	require.NotEqual(t, 200, status)
	status, _, _ = c.json(t, "PUT", update, "root", op, proof(op))
	require.Equal(t, 409, status)
	var after model.Token
	require.NoError(t, c.db.First(&after, token.Id).Error)
	require.True(t, after.Key == key)
	require.Equal(t, 89, after.RemainQuota)
	require.Equal(t, 23, after.UsedQuota)
	require.Equal(t, "auto", after.Group)
	require.True(t, after.CrossGroupRetry)
	require.JSONEq(t, `["vip","default"]`, after.AutoGroups)
	var events []model.AuditLog
	require.NoError(t, model.LOG_DB.Where("action = ? AND user_id = ?", "user.update_token_routing", c.users["root"].Id).Find(&events).Error)
	require.Len(t, events, 1)
	require.True(t, events[0].Success)
	auditID, err := common.Marshal(events[0].Other.Op.Params["target_user_id"])
	require.NoError(t, err)
	require.Equal(t, fmt.Sprint(owner), string(auditID))
	status, _, resp = c.json(t, "GET", path+"/tokens", "root", nil, "")
	require.Equal(t, 200, status)
	op["revision"] = resp["data"].(map[string]any)["items"].([]any)[0].(map[string]any)["revision"]
	op["group"], op["auto_groups"], op["cross_group_retry"] = "default", []string{}, false
	status, _, _ = c.json(t, "PUT", update, "root", op, proof(op))
	require.Equal(t, 200, status)
	require.NoError(t, c.db.First(&after, token.Id).Error)
	require.False(t, after.CrossGroupRetry)
	require.Empty(t, after.AutoGroups)
	var foreign model.Token
	require.NoError(t, c.db.Where("user_id = ?", c.users["owner"].Id).First(&foreign).Error)
	op["token_id"] = foreign.Id
	status, _, _ = c.json(t, "PUT", fmt.Sprintf("%s/tokens/%d", path, foreign.Id), "root", op, proof(op))
	require.Equal(t, 404, status)
	common.IsMasterNode = true
	require.NoError(t, model.InitOAuthGrantStore(true))
	common.IsMasterNode = false
	_, source, derived := seedOAuthDerivedK1aSource(t, c.organizationHTTPFixture)
	derivedPath := fmt.Sprintf("/api/user-view/%d/tokens", derived.UserId)
	status, _, resp = c.json(t, "GET", derivedPath, "root", nil, "")
	require.Equal(t, 200, status)
	require.Len(t, resp["data"].(map[string]any)["items"], 1)
	op["user_id"], op["token_id"] = derived.UserId, derived.Id
	status, _, _ = c.json(t, "PUT", fmt.Sprintf("%s/%d", derivedPath, derived.Id), "root", op, proof(op))
	require.Equal(t, 404, status)
	// Simulate a broken issuance row with a surviving key reference.
	require.NoError(t, c.db.Model(source).UpdateColumn("token_id", nil).Error)
	status, _, _ = c.json(t, "GET", derivedPath, "root", nil, "")
	require.Equal(t, http.StatusServiceUnavailable, status)
}
