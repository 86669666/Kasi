package controller

import (
	"maps"
	"net/http"
	"slices"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"strconv"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/gin-gonic/gin"
)

func filterPricingByUsableGroups(pricing []model.Pricing, usableGroup map[string]string) []model.Pricing {
	if len(pricing) == 0 {
		return pricing
	}
	if len(usableGroup) == 0 {
		return []model.Pricing{}
	}

	filtered := make([]model.Pricing, 0, len(pricing))
	for _, item := range pricing {
		// The pricing cache is shared by all viewers.
		groups := make([]string, 0, len(item.EnableGroup))
		for _, group := range item.EnableGroup {
			if _, ok := usableGroup[group]; ok || group == "all" {
				groups = append(groups, group)
			}
		}
		if len(groups) > 0 {
			item.EnableGroup = groups
			filtered = append(filtered, item)
		}
	}
	return filtered
}

type pricingWithCapabilityMetadata struct {
	model.Pricing
	// Declare the enrichment fields here because embedding both source structs
	// makes their description tags conflict. An empty declaration clears the text.
	ContextLength    *int64                               `json:"context_length,omitempty"`
	MaxOutputTokens  *int64                               `json:"max_output_tokens,omitempty"`
	Vision           *bool                                `json:"vision,omitempty"`
	Provider         *string                              `json:"provider,omitempty"`
	ReasoningEfforts *[]string                            `json:"reasoning_efforts,omitempty"`
	Reasoning        *bool                                `json:"reasoning,omitempty"`
	ToolUse          *bool                                `json:"tool_use,omitempty"`
	Capabilities     *[]string                            `json:"capabilities,omitempty"`
	InputModalities  *[]string                            `json:"input_modalities,omitempty"`
	OutputModalities *[]string                            `json:"output_modalities,omitempty"`
	DisplayName      *string                              `json:"display_name,omitempty"`
	Description      *string                              `json:"description,omitempty"`
	Source           *model.ModelCapabilityMetadataSource `json:"metadata_source,omitempty"`
}

func projectPricingCapabilityMetadata(pricing []model.Pricing) []pricingWithCapabilityMetadata {
	if pricing == nil {
		return nil
	}
	metadata := model.ModelCapabilityMetadataSnapshot()
	result := make([]pricingWithCapabilityMetadata, len(pricing))
	for i, item := range pricing {
		declaration := metadata[item.ModelName]
		description := declaration.Description
		if description == nil && item.Description != "" {
			description = &item.Description
		}
		result[i] = pricingWithCapabilityMetadata{
			Pricing:          item,
			ContextLength:    declaration.ContextLength,
			MaxOutputTokens:  declaration.MaxOutputTokens,
			Vision:           declaration.Vision,
			Reasoning:        declaration.Reasoning,
			Provider:         declaration.Provider,
			ReasoningEfforts: declaration.ReasoningEfforts,
			ToolUse:          declaration.ToolUse,
			Capabilities:     declaration.Capabilities,
			InputModalities:  declaration.InputModalities,
			OutputModalities: declaration.OutputModalities,
			DisplayName:      declaration.DisplayName,
			Description:      description,
			Source:           declaration.Source,
		}
	}
	return result
}

func GetPricing(c *gin.Context) {
	if selected, trusted := middleware.TokenPricingRequest(c); selected {
		c.Header("Cache-Control", "private, no-store")
		token, ownerGroup, authenticated := middleware.GetReadOnlyToken(c)
		if !trusted || !authenticated {
			c.JSON(http.StatusUnauthorized, gin.H{"success": false, "message": "Invalid Bearer token"})
			return
		}
		writeTokenPricing(c, token, ownerGroup)
		return
	}
	pricing := model.GetPricing()
	userId, exists := c.Get("id")
	usableGroup := map[string]string{}
	groupRatio := map[string]float64{}
	maps.Copy(groupRatio, ratio_setting.GetGroupRatioCopy())
	var group string
	if exists {
		user, err := model.GetUserCache(userId.(int))
		if err == nil {
			group = user.Group
			for g := range groupRatio {
				ratio, ok := ratio_setting.GetGroupGroupRatio(group, g)
				if ok {
					groupRatio[g] = ratio
				}
			}
		}
	}

	usableGroup = service.GetUserUsableGroups(group)
	pricing = filterPricingByUsableGroups(pricing, usableGroup)
	// check groupRatio contains usableGroup
	for group := range ratio_setting.GetGroupRatioCopy() {
		if _, ok := usableGroup[group]; !ok {
			delete(groupRatio, group)
			continue
		}
	}

	c.JSON(200, gin.H{
		"success":            true,
		"data":               projectPricingCapabilityMetadata(pricing),
		"vendors":            model.GetVendors(),
		"group_ratio":        groupRatio,
		"usable_group":       usableGroup,
		"supported_endpoint": model.GetSupportedEndpointMap(),
		"auto_groups":        service.GetUserAutoGroup(group),
		"model_order":        service.BuildModelSquareOrder(pricing),
		"pricing_version":    "a42d372ccf0b5dd13ecf71203521f9d2",
	})
}

func writeTokenPricing(c *gin.Context, token model.Token, ownerGroup string) {
	group := token.Group
	if group == "" {
		group = ownerGroup
	}
	permitted := service.GetUserUsableGroups(ownerGroup)
	candidates := []string{}
	autoGroups := []string{}
	if group == "auto" {
		if _, allowed := permitted["auto"]; allowed {
			custom, err := token.GetAutoGroups()
			if err == nil {
				if len(custom) == 0 {
					candidates = service.GetUserAutoGroup(ownerGroup)
				} else {
					candidates = service.FilterUserTokenAutoGroups(ownerGroup, custom)
				}
			}
		}
	} else if service.IsUserSelectableGroup(ownerGroup, group) {
		candidates = append(candidates, group)
	}
	candidates = slices.DeleteFunc(candidates, func(candidate string) bool { return candidate == "all" })
	if group == "auto" {
		autoGroups = candidates
	}
	usableGroups := make(map[string]string, len(candidates))
	groupRatios := make(map[string]float64, len(candidates))
	for _, candidate := range candidates {
		usableGroups[candidate] = permitted[candidate]
		groupRatios[candidate] = service.GetUserGroupRatio(ownerGroup, candidate)
	}
	cached := model.GetPricing()
	pricing := make([]model.Pricing, 0, len(cached))
	for _, item := range cached {
		groups := make([]string, 0, len(candidates))
		all := slices.Contains(item.EnableGroup, "all")
		for _, candidate := range candidates {
			if all || slices.Contains(item.EnableGroup, candidate) {
				groups = append(groups, candidate)
			}
		}
		if len(groups) == 0 {
			continue
		}
		item.EnableGroup = groups
		pricing = append(pricing, item)
	}
	c.JSON(http.StatusOK, gin.H{
		"success":            true,
		"data":               projectPricingCapabilityMetadata(pricing),
		"group":              group,
		"vendors":            model.GetVendors(),
		"group_ratio":        groupRatios,
		"usable_group":       usableGroups,
		"supported_endpoint": model.GetSupportedEndpointMap(),
		"auto_groups":        autoGroups,
		"pricing_version":    "a42d372ccf0b5dd13ecf71203521f9d2",
	})
}

type modelSquareUsage struct {
	ModelName  string `json:"model_name"`
	Icon       string `json:"icon,omitempty"`
	VendorName string `json:"vendor_name,omitempty"`
	VendorIcon string `json:"vendor_icon,omitempty"`
	Requests   int64  `json:"requests"`
	Tokens     int64  `json:"tokens"`
}

// GetModelSquareUsage lists every model of the model square, whichever group
// can see it, with its usage for the order preview.
func GetModelSquareUsage(c *gin.Context) {
	days := c.DefaultQuery("days", "7")
	if err := operation_setting.ValidateModelSquareOption("model_square_setting.sort_days", days); err != nil {
		common.ApiErrorStatus(c, http.StatusBadRequest, err)
		return
	}
	dayCount, _ := strconv.Atoi(days)
	totals, err := service.GetModelUsageTotals(dayCount)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	usage := make(map[string]model.ModelUsageTotal, len(totals))
	for _, total := range totals {
		usage[total.ModelName] = total
	}
	pricing := model.GetPricing()
	vendors := make(map[int]model.PricingVendor)
	for _, vendor := range model.GetVendors() {
		vendors[vendor.ID] = vendor
	}
	rows := make([]modelSquareUsage, 0, len(pricing))
	for _, item := range pricing {
		vendor := vendors[item.VendorID]
		total := usage[item.ModelName]
		rows = append(rows, modelSquareUsage{
			ModelName:  item.ModelName,
			Icon:       item.Icon,
			VendorName: vendor.Name,
			VendorIcon: vendor.Icon,
			Requests:   total.Requests,
			Tokens:     total.Tokens,
		})
	}
	common.ApiSuccess(c, rows)
}

func ResetModelRatio(c *gin.Context) {
	defaultStr := ratio_setting.DefaultModelRatio2JSONString()
	err := model.UpdateOption("ModelRatio", defaultStr)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	err = ratio_setting.UpdateModelRatioByJSONString(defaultStr)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccessT(c, "Model ratios reset", nil)
}
