package controller

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// Never replace the authenticated principal with the owner of the data.
func userViewTarget(c *gin.Context) (*model.User, service.AuthIdentity) {
	actor, ok := middleware.GetSessionAuthIdentity(c)
	org, code := middleware.OrganizationSelection(c)
	id, err := strconv.Atoi(c.Param("id"))
	if !ok || c.GetBool("use_access_token") || c.GetInt("role") != common.RoleRootUser || org != 0 || code != "" || err != nil || id <= 0 || actor.UserID == id {
		c.AbortWithStatus(http.StatusForbidden)
		return nil, actor
	}
	var target model.User
	if err := model.DB.WithContext(c.Request.Context()).Select("id", "username", "group").Where("role = ?", common.RoleCommonUser).First(&target, id).Error; err != nil {
		c.AbortWithStatus(http.StatusNotFound)
		return nil, actor
	}
	return &target, actor
}

func UserViewTokens(c *gin.Context) {
	user, _ := userViewTarget(c)
	if user == nil {
		return
	}
	page := common.GetPageQuery(c)
	if page.Page < 1 || page.PageSize < 1 {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	items, total, err := model.UserViewTokens(c.Request.Context(), user, page.GetStartIdx(), page.GetPageSize())
	if err != nil {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	groups := map[string]any{}
	for name, desc := range service.GetUserUsableGroups(user.Group) {
		if name == "auto" {
			groups[name] = gin.H{"desc": desc, "ratio": "auto"}
		} else if service.IsUserSelectableGroup(user.Group, name) {
			groups[name] = gin.H{"desc": desc, "ratio": service.GetUserGroupRatio(user.Group, name)}
		}
	}
	recordManageAuditFor(c, user.Id, "user.view_tokens", nil)
	common.ApiSuccess(c, gin.H{"username": user.Username, "user_group": user.Group, "items": items, "total": total, "groups": groups, "defaults": service.GetUserAutoGroup(user.Group), "max_count": setting.GetMaxTokenAutoGroups()})
}

func allowedUserRouting(owner string, r model.TokenRouting) bool {
	if r.Group != "auto" {
		return !r.CrossGroupRetry && len(r.AutoGroups) == 0 && (r.Group == "" || service.IsUserSelectableGroup(owner, r.Group))
	}
	if !service.GroupInUserUsableGroups(owner, "auto") || len(r.AutoGroups) > setting.GetMaxTokenAutoGroups() {
		return false
	}
	if len(r.AutoGroups) == 0 {
		return len(service.GetUserAutoGroup(owner)) > 0
	}
	seen := map[string]bool{}
	for _, group := range r.AutoGroups {
		if seen[group] || !service.IsUserSelectableGroup(owner, group) {
			return false
		}
		seen[group] = true
	}
	return true
}

func UpdateUserViewRouting(c *gin.Context) {
	user, actor := userViewTarget(c)
	if user == nil {
		return
	}
	tokenID, err := strconv.Atoi(c.Param("token_id"))
	if err != nil || tokenID <= 0 {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10))
	if err != nil {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	op, err := service.ParseUserRouting(raw)
	if err != nil || op.UserID != user.Id || op.TokenID != tokenID || !allowedUserRouting(user.Group, op.TokenRouting) {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	proof := requireAdminUserProof(c, service.VerificationScopeUserRouting, op)
	if proof == nil {
		return
	}
	previous, err := model.UpdateUserViewRouting(c.Request.Context(), actor, user.Id, tokenID, op.Revision, op.TokenRouting, allowedUserRouting)
	switch {
	case errors.Is(err, model.ErrUserViewConflict):
		c.AbortWithStatus(http.StatusConflict)
		return
	case errors.Is(err, gorm.ErrRecordNotFound):
		c.AbortWithStatus(http.StatusNotFound)
		return
	case err != nil:
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	recordManageAuditFor(c, user.Id, "user.update_token_routing", map[string]any{
		"token_id": tokenID, "verification_method": proof.Method,
		"previous_group": previous.Group, "previous_auto_groups": previous.AutoGroups, "previous_cross_group_retry": previous.CrossGroupRetry,
		"group": op.Group, "auto_groups": op.AutoGroups, "cross_group_retry": op.CrossGroupRetry,
	})
	common.ApiSuccess(c, true)
}

// Retain accounting fields from the personal projection, excluding raw
// messages, request headers, addresses and upstream diagnostics.
var userViewBillingFields = strings.Fields(`
 input_tokens_total usage_semantic cache_write_tokens cache_tokens cache_read_reported image_cache_tokens billing_tokens
 cache_creation_tokens cache_creation_tokens_5m cache_creation_tokens_1h cache_creation_tokens_12h claude
 model_ratio completion_ratio model_price group_ratio user_group_ratio cache_ratio cache_creation_ratio
 cache_creation_ratio_5m cache_creation_ratio_1h cache_creation_ratio_12h audio_ratio audio_completion_ratio frt
 billing_mode billing_unit fixed_price image_count expr_b64 matched_tier request_rules usage_facts
 image image_ratio image_output audio audio_input audio_output text_input text_output
 web_search web_search_call_count web_search_price file_search file_search_call_count file_search_price
 tool_surcharges audio_input_seperate_price audio_input_token_count audio_input_price
 image_generation_call image_generation_call_price image_generation_call_count billing_source group subscription_plan_id subscription_plan_title subscription_id subscription_pre_consumed subscription_post_delta subscription_consumed subscription_remain subscription_total
 violation_fee violation_fee_code violation_fee_marker fee_quota empty_failure
`)

func UserViewLogs(c *gin.Context) {
	user, _ := userViewTarget(c)
	if user == nil {
		return
	}
	page := common.GetPageQueryWithPageAlias(c)
	if page.Page < 1 || page.PageSize < 1 {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	filter := logFilterFromQuery(c, false)
	filter.UpstreamRequestId = ""
	start, err := limitLogTimeRange(filter.StartTimestamp, filter.EndTimestamp)
	if err != nil {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	filter.StartTimestamp = start
	logs, total, err := model.GetUserLogs(user.Id, filter, page.GetStartIdx(), page.GetPageSize())
	if err != nil {
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	rows := make([]gin.H, 0, len(logs))
	for _, l := range logs {
		var other map[string]common.RawMessage
		billing := map[string]common.RawMessage{}
		if common.UnmarshalJsonStr(l.Other, &other) == nil {
			for _, name := range userViewBillingFields {
				if v, ok := other[name]; ok {
					billing[name] = v
				}
			}
		}
		data, err := common.Marshal(billing)
		if err != nil {
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		rows = append(rows, gin.H{"id": l.Id, "user_id": user.Id, "created_at": l.CreatedAt, "type": l.Type, "model_name": l.ModelName, "token_id": l.TokenId, "token_name": l.TokenName, "group": l.Group, "quota": l.Quota, "prompt_tokens": l.PromptTokens, "completion_tokens": l.CompletionTokens, "use_time": l.UseTime, "is_stream": l.IsStream, "request_id": l.RequestId, "other": string(data), "content": ""})
	}
	recordManageAuditFor(c, user.Id, "user.view_logs", nil)
	common.ApiSuccess(c, gin.H{"username": user.Username, "items": rows, "total": total})
}
