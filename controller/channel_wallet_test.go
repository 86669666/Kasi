package controller

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestNativeChannelAfterDetection(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer fixture" {
			w.WriteHeader(403)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"data":[{"id":"model-a"}]}`))
	}))
	defer s.Close()
	ch := &model.Channel{Id: 6, Type: constant.ChannelTypeOpenAI, Status: 1, Key: "fixture", BaseURL: &s.URL, OtherSettings: `{"upstream_model_update_last_check_time":1797323071}`}
	setupTaskPluginBindChannelTest(t)
	ch.Name = "native"
	ch.Models = "model-a"
	ch.Group = "default"
	require.NoError(t, model.DB.Create(ch).Error)
	res := putUpdateChannel(t, 1, common.RoleRootUser, `{"id":6,"name":"updated","type":1,"models":"model-a","group":"default","settings":"{\"upstream_model_update_last_check_time\":1797323071}"}`)
	require.Contains(t, res.Body.String(), `"success":true`)
	require.NoError(t, model.DB.First(ch, 6).Error)
	require.Equal(t, "updated", ch.Name)
	require.Equal(t, "fixture", ch.Key)
	names, err := fetchChannelUpstreamModelIDs(ch)
	require.NoError(t, err)
	require.Equal(t, []string{"model-a"}, names)
}

func TestNativeRelayChannelTest(t *testing.T) {
	setupTaskPluginBindChannelTest(t)
	t.Setenv("CHANNEL_EGRESS_SOCKET", "")
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer fixture" {
			w.WriteHeader(403)
			return
		}
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"object":"chat.completion","id":"fixture","model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	defer s.Close()
	ratio_setting.InitRatioSettings()
	u := model.User{Username: "tester", Group: "default", Role: common.RoleRootUser, Status: common.UserStatusEnabled, Quota: 100000}
	require.NoError(t, model.DB.Create(&u).Error)
	ch := model.Channel{Id: 6, Name: "fixture", Group: "default", Models: "gpt-4o-mini", Type: constant.ChannelTypeOpenAI, Status: 1, Key: "fixture", BaseURL: &s.URL, OtherSettings: `{"upstream_model_update_last_check_time":1797323071}`}
	require.NoError(t, model.DB.Create(&ch).Error)
	got := testChannel(t.Context(), &ch, u.Id, "gpt-4o-mini", "", false)
	require.NoError(t, got.localErr)
	require.Nil(t, got.newAPIError)
	require.Equal(t, int32(1), calls.Load())
}
