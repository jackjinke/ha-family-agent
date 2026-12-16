// Package tools executes household tools under server-derived policy.
package tools

import (
	"context"
	"encoding/json"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
)

const (
	LatencyFast   = "fast"
	LatencyNormal = "normal"
	LatencySlow   = "slow"
)

type ToolDef struct {
	Name         string
	Description  string
	Parameters   json.RawMessage
	Placeholder  string
	LatencyClass string
}

type ToolCall struct {
	CallID    string
	Name      string
	Arguments json.RawMessage
}

type ToolResult struct {
	CallID         string
	Output         string
	IsError        bool
	Denied         bool
	TouchedPrivate bool
	RuleID         string
}

type Registry interface {
	Definitions(node domain.NodeProfile, policy domain.Policy) []ToolDef
	Execute(ctx context.Context, node domain.NodeProfile, speaker domain.SpeakerContext, call ToolCall) ToolResult
}
