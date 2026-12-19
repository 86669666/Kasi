package controller

import (
	"io"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

func OrganizationRequestStatus(platform bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		identity, data, _, err := organizationRequest(c, false, false, 1024, false)
		if err != nil {
			writeOrganizationLifecycleError(c, err)
			return
		}
		var body struct {
			Request string `json:"request_id"`
			Source  string `json:"source"`
			Actor   string `json:"actor_id"`
			Key     string `json:"key_id"`
		}
		required := []string{"request_id", "source"}
		if platform {
			required = append(required, "actor_id")
		}
		org, e := service.OrganizationDecimal(c.Param("org_id"), false)
		if e != nil || common.ValidateStrictJSONObject(data) != nil || common.ValidateJSONObjectFields(data, required, []string{"key_id"}) != nil || common.UnmarshalStrictObject(data, &body) != nil {
			writeOrganizationLifecycleError(c, model.ErrOrganizationInvalidInput)
			return
		}
		var actor, key int64
		if platform {
			actor, e = service.OrganizationDecimal(body.Actor, false)
			if e != nil || int64(int(actor)) != actor {
				writeOrganizationLifecycleError(c, model.ErrOrganizationInvalidInput)
				return
			}
		}
		if body.Source == "key" {
			key, e = service.OrganizationDecimal(body.Key, false)
		} else if body.Key != "" || body.Source != "oauth" && body.Source != "dashboard" {
			e = model.ErrOrganizationInvalidInput
		}
		if e != nil {
			writeOrganizationLifecycleError(c, model.ErrOrganizationInvalidInput)
			return
		}
		out, e := model.ReadOrganizationRequestStatus(c.Request.Context(), identity, org, int(actor), body.Request, body.Source == "oauth", key)
		if e != nil {
			writeOrganizationLifecycleError(c, e)
			return
		}
		common.ApiSuccess(c, out)
	}
}

func OrganizationOAuthRequestStatus(c *gin.Context) {
	a := organizationOAuth(c)
	if a == nil {
		return
	}
	var body struct {
		ID string `json:"organization_id"`
	}
	data, e := io.ReadAll(io.LimitReader(c.Request.Body, 1025))
	if e != nil || len(data) > 1024 || len(c.Request.Header.Values("Idempotency-Key")) != 1 || common.ValidateStrictJSONObject(data) != nil || common.ValidateJSONObjectFields(data, []string{"organization_id"}, nil) != nil || common.UnmarshalStrictObject(data, &body) != nil {
		c.AbortWithStatus(400)
		return
	}
	id, ok := middleware.ParseOrganizationDecimal(body.ID)
	if !ok || id <= 0 {
		c.AbortWithStatus(400)
		return
	}
	out, e := a.RequestStatus(c.Request.Context(), id, c.GetHeader("Idempotency-Key"))
	if e != nil {
		writeOrganizationLifecycleError(c, e)
		return
	}
	c.JSON(http.StatusOK, out)
}
