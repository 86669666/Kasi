package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/billing_setting"
)

const officialPresetPath = "/llm-metadata/api/newapi/ratio_config-v1-base.json"

// Match the raw console contract, before URL normalization or channel lookup.
// A reserved source must never fall back to a generic network request.
func presetRoute(u dto.UpstreamDTO) string {
	switch {
	case u.ID == officialRatioPresetID && u.BaseURL == officialRatioPresetBaseURL && u.Endpoint == officialPresetPath:
		return "/official"
	case u.ID == modelsDevPresetID && u.BaseURL == modelsDevPresetBaseURL && u.Endpoint == modelsDevPresetBaseURL+modelsDevPath:
		return "/models"
	}
	return ""
}

func readPricingPreset(ctx context.Context, source dto.UpstreamDTO) (map[string]any, error) {
	route := presetRoute(source)
	if route == "" {
		return nil, errors.New("invalid pricing preset")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://prices"+route, nil)
	if err != nil {
		return nil, err
	}
	transport := http.Transport{DisableCompression: true, DisableKeepAlives: true, MaxResponseHeaderBytes: 8192, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", "/run/price-presets/read.sock")
	}}
	res, err := transport.RoundTrip(req)
	if err != nil {
		return nil, errors.New("pricing preset unavailable")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Encoding") != "" {
		return nil, errors.New("pricing preset unavailable")
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxRatioConfigBytes+1))
	if err != nil || len(body) > maxRatioConfigBytes {
		return nil, errors.New("invalid pricing preset response")
	}
	return parsePricingPreset(body, route)
}

func parsePricingPreset(body []byte, route string) (map[string]any, error) {
	invalid := errors.New("invalid pricing preset response")
	var data map[string]any
	if route == "/models" {
		var raw json.RawMessage
		if common.Unmarshal(body, &raw) != nil {
			return nil, invalid
		}
		var err error
		data, err = convertModelsDevToRatioData(bytes.NewReader(body))
		if err != nil {
			return nil, invalid
		}
	} else {
		var result struct {
			Success bool           `json:"success"`
			Data    map[string]any `json:"data"`
		}
		if common.Unmarshal(body, &result) != nil || !result.Success {
			return nil, invalid
		}
		data = result.Data
	}
	normalized := effectivePricingSyncData(data)
	for _, field := range []string{"model_ratio", "model_price", billing_setting.BillingExprField} {
		if len(valueMap(normalized[field])) > 0 {
			return data, nil
		}
	}
	return nil, invalid
}
