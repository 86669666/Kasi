package controller

import (
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestPersonalModelCatalog(t *testing.T) {
	const key = model.ModelCapabilityMetadataOptionKey
	common.OptionMapRWMutex.Lock()
	original := common.OptionMap
	common.OptionMap = make(map[string]string)
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		common.OptionMapRWMutex.Lock()
		common.OptionMap = original
		common.OptionMapRWMutex.Unlock()
	})
	set := func(raw string) {
		common.OptionMapRWMutex.Lock()
		common.OptionMap[key] = raw
		common.OptionMapRWMutex.Unlock()
	}
	read := func(ids ...string) []map[string]any {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.JSON(200, personalModelCatalog(ids))
		var rows []map[string]any
		require.NoError(t, common.Unmarshal(w.Body.Bytes(), &rows))
		require.NotNil(t, rows)
		require.Len(t, rows, len(ids))
		for i, id := range ids {
			require.Equal(t, id, rows[i]["id"])
		}
		return rows
	}
	baseline := read("Visible", "visible", "Visible-2", "alias")
	set(`{"Visible":{"context_length":4096,"max_output_tokens":128,"tool_use":false,"output_modalities":[]},"other":{"description":"private"}}`)
	require.Empty(t, read())
	rows := read("Visible", "visible", "Visible-2", "alias")
	require.Equal(t, baseline[1:], rows[1:])
	require.Equal(t, float64(4096), rows[0]["context_length"])
	require.Equal(t, float64(128), rows[0]["max_output_tokens"])
	require.Equal(t, false, rows[0]["tool_use"])
	require.Equal(t, []any{}, rows[0]["output_modalities"])
	require.NotContains(t, rows[0], "vision")
	require.NotContains(t, rows[0], "description")
	source := rows[0]["metadata_source"].(map[string]any)
	require.Equal(t, "administrator", source["kind"])
	require.Regexp(t, "^sha256:[0-9a-f]{64}$", source["version"])
	require.Equal(t, "private", read("other")[0]["description"])
	set(`{"Visible":{"context_length":4096,"max_output_tokens":128,"tool_use":false,"output_modalities":[]},"alias":{"capabilities":[]}}`)
	require.Equal(t, rows[0], read("Visible")[0])
	require.Equal(t, []any{}, read("alias")[0]["capabilities"])
	set(`{"Visible":{"description":""}}`)
	changed := read("Visible")[0]
	require.NotEqual(t, source, changed["metadata_source"])
	require.Equal(t, "", changed["description"])
	require.NotContains(t, changed, "context_length")
	set(`{"Visible":{"provider":"openai","vision":true,"reasoning":true,"reasoning_efforts":["low","xhigh","max"]}}`)
	rows = read("Visible", "alias")
	require.Equal(t, "openai", rows[0]["provider"])
	require.Equal(t, true, rows[0]["vision"])
	require.Equal(t, []any{"low", "xhigh", "max"}, rows[0]["reasoning_efforts"])
	require.Equal(t, baseline[3], rows[1])
	for _, bad := range []string{
		`{"provider":"https://private.example"}`, `{"provider":"not a provider"}`,
		`{"reasoning_efforts":["high"]}`, `{"reasoning":false,"reasoning_efforts":["low"]}`,
		`{"reasoning":true,"reasoning_efforts":["low","low"]}`, `{"reasoning":true,"reasoning_efforts":["high","low"]}`,
		`{"reasoning":true,"reasoning_efforts":["unknown"]}`, `{"reasoning":true,"reasoning_efforts":[]}`,
	} {
		_, err := model.ParseModelCapabilityMetadata(`{"Visible":` + bad + `}`)
		require.Error(t, err)
	}
	for _, raw := range []string{`{"Visible":{"context_length":0}}`, `{}`} {
		set(raw)
		require.Equal(t, baseline, read("Visible", "visible", "Visible-2", "alias"))
	}
}
