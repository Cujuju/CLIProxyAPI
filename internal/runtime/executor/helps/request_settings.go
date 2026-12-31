package helps

import (
	"net/http"
	"sort"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func extractRequestSettings(payload []byte, format string) *usage.RequestSettings {
	return requestSettingsFrom(func(path string) ojson.Result { return ojson.GetBytesNoCopy(payload, path) }, format)
}

func requestSettingsFrom(get func(string) ojson.Result, format string) *usage.RequestSettings {
	settings := &usage.RequestSettings{}
	var maxTokens ojson.Result
	switch format {
	case "claude":
		switch mode := get("thinking.type").String(); mode {
		case "adaptive", "enabled", "disabled":
			settings.Thinking = strings.Clone(mode)
		}
		if budget := get("thinking.budget_tokens"); budget.Type == ojson.Number {
			value := budget.Int()
			settings.ThinkingBudget = &value
		}
		maxTokens = get("max_tokens")
	case "openai", "openai-response", "codex":
		maxTokens = firstExistingSetting(get, "max_completion_tokens", "max_output_tokens", "max_tokens")
		if firstExistingSetting(get, "reasoning.effort", "reasoning_effort").String() == "none" {
			settings.Thinking = "disabled"
		}
	}
	if maxTokens.Type == ojson.Number {
		value := maxTokens.Int()
		settings.MaxTokens = &value
	}
	if settings.Thinking == "" && settings.ThinkingBudget == nil && settings.MaxTokens == nil {
		return nil
	}
	return settings
}

func firstExistingSetting(get func(string) ojson.Result, paths ...string) ojson.Result {
	for _, path := range paths {
		if node := get(path); node.Exists() {
			return node
		}
	}
	return ojson.Result{}
}

// SetRequestBetas snapshots the final upstream Anthropic beta header.
func (r *UsageReporter) SetRequestBetas(headers http.Header) {
	if r == nil {
		return
	}
	unique := map[string]bool{}
	for _, value := range headers.Values("Anthropic-Beta") {
		for _, beta := range strings.Split(value, ",") {
			if beta = strings.TrimSpace(beta); beta != "" {
				unique[beta] = true
			}
		}
	}
	if r.requestSettings == nil && len(unique) == 0 {
		return
	}
	if r.requestSettings == nil {
		r.requestSettings = &usage.RequestSettings{}
	}
	r.requestSettings.Betas = nil
	for beta := range unique {
		r.requestSettings.Betas = append(r.requestSettings.Betas, beta)
	}
	sort.Strings(r.requestSettings.Betas)
}
