package service

import (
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
func TestManagedStream(t *testing.T) {
	truncate(t)
	db := model.DB
	require.NoError(t, db.AutoMigrate(&model.PersonalInferenceCharge{}, &model.QuotaData{}))
	t.Cleanup(func() { db.Exec("DELETE FROM personal_inference_charges"); db.Exec("DELETE FROM quota_data") })
	seedUser(t, 683, 0)
	for i, raw := range []string{"", `{"Text":"answer"}`, "{\"Text\":\"answer\"}\n{\"Done\":true,\"Input\":10,\"Output\":4}\n"} {
		r := model.PersonalInferenceCharge{Ref: model.PersonalInferenceRef(raw + "case"), UserID: 683, Amount: 500, ChannelID: 5, State: "reserved", Version: 1, GrantRevision: 1, GrantRef: model.PersonalInferenceRef("grant"), UserGroup: "default", ModelName: managedModel}
		require.NoError(t, db.Create(&r).Error)
		b := &personalCharge{receipt: r}
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		require.Equal(t, i == 2, emitManaged(c, b, "test", strings.NewReader(raw)))
		b.Refund(c)
		b.Refund(c)
		var logs []model.Log
		require.NoError(t, db.Where("user_id = ?", 683).Find(&logs).Error)
		require.Len(t, logs, i)
		require.Equal(t, 500, getUserQuota(t, 683))
		require.Equal(t, i == 2, strings.Contains(w.Body.String(), "[DONE]"))
	}
}
