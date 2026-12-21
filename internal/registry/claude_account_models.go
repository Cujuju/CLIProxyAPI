package registry

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
)

type claudeCapability struct {
	Supported bool `json:"supported"`
}

type claudeModel struct {
	ID            string `json:"id"`
	DisplayName   string `json:"display_name"`
	Created       string `json:"created_at"`
	ContextLength int    `json:"max_input_tokens"`
	MaxTokens     int    `json:"max_tokens"`
	Capabilities  struct {
		Image    claudeCapability           `json:"image_input"`
		Effort   map[string]json.RawMessage `json:"effort"`
		Thinking struct {
			Supported bool                        `json:"supported"`
			Types     map[string]claudeCapability `json:"types"`
		} `json:"thinking"`
		ServerTools struct {
			WebSearch *claudeCapability `json:"web_search"`
		} `json:"server_tools"`
	} `json:"capabilities"`
}

func (m claudeModel) modelInfo() *ModelInfo {
	info := &ModelInfo{ID: strings.TrimSpace(m.ID), DisplayName: m.DisplayName, Object: "model", OwnedBy: "anthropic", Type: "claude",
		ContextLength: m.ContextLength, MaxCompletionTokens: m.MaxTokens,
		SupportedInputModalities: []string{"text"}, SupportedOutputModalities: []string{"text"}}
	if created, err := time.Parse(time.RFC3339, m.Created); err == nil {
		info.Created = created.Unix()
	}
	caps := m.Capabilities
	if caps.Image.Supported {
		info.SupportedInputModalities = append(info.SupportedInputModalities, "image")
	}
	if search := caps.ServerTools.WebSearch; search != nil {
		info.NativeCapabilities = &NativeCapabilities{WebSearch: &search.Supported}
	}
	if caps.Thinking.Supported {
		types := caps.Thinking.Types
		thinking := &ThinkingSupport{DynamicAllowed: types["adaptive"].Supported, ZeroAllowed: types["disabled"].Supported}
		if !thinking.ZeroAllowed && types["between_tools"].Supported {
			thinking.ZeroAllowed = true
			thinking.DisableType = "between_tools"
		}
		for _, level := range []string{"low", "medium", "high", "xhigh", "max"} {
			var capability claudeCapability
			if raw := caps.Effort[level]; raw != nil && json.Unmarshal(raw, &capability) == nil && capability.Supported {
				thinking.Levels = append(thinking.Levels, level)
			}
		}
		info.Thinking = thinking
	}
	return info
}

// ClaudeAccountModels keeps the cached catalog immutable across alias and settings application.
type ClaudeAccountModels struct{ models []*ModelInfo }

func (list ClaudeAccountModels) Models() []*ModelInfo { return cloneModelInfos(list.models) }

// ReadClaudeAccountModels accepts only complete snapshots. A failed page must not withdraw routes.
func ReadClaudeAccountModels(fetch func(after string) ([]byte, error)) (ClaudeAccountModels, error) {
	var models []*ModelInfo
	seen := make(map[string]bool)
	after := ""
	for {
		body, err := fetch(after)
		if err != nil {
			return ClaudeAccountModels{}, err
		}
		var page struct {
			Data    []claudeModel `json:"data"`
			HasMore bool          `json:"has_more"`
			LastID  string        `json:"last_id"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return ClaudeAccountModels{}, fmt.Errorf("parse Claude models: %w", err)
		}
		if len(page.Data) == 0 {
			return ClaudeAccountModels{}, errors.New("empty Claude model page")
		}
		for _, entry := range page.Data {
			info := entry.modelInfo()
			if info.ID == "" || seen[info.ID] {
				return ClaudeAccountModels{}, errors.New("missing or repeated Claude model ID")
			}
			seen[info.ID] = true
			models = append(models, info)
		}
		if !page.HasMore {
			return ClaudeAccountModels{models}, nil
		}
		if page.LastID != models[len(models)-1].ID {
			return ClaudeAccountModels{}, errors.New("invalid Claude model cursor")
		}
		after = page.LastID
	}
}
