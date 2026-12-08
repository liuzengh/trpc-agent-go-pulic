//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package cliagent

import (
	"encoding/json"
	"fmt"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

// CheckpointStateKey returns the session.State key used to persist an agent's
// externalized engine.Checkpoint via Event.StateDelta.
func CheckpointStateKey(agentName string) string {
	return "cli.checkpoint." + agentName
}

// ProjectEvent translates one canonical engine.Event into zero or one
// trpc-agent-go *event.Event without adding business orchestration state.
func ProjectEvent(invID, author string, ev engine.Event, fullText string) *event.Event {
	switch p := ev.Payload.(type) {
	case engine.TextDelta:
		return event.NewResponseEvent(invID, author, &model.Response{
			Object:    model.ObjectTypeChatCompletionChunk,
			IsPartial: true,
			Choices: []model.Choice{{
				Index: 0,
				Delta: model.Message{
					Role:    model.RoleAssistant,
					Content: p.Delta,
				},
			}},
		})

	case engine.ReasoningDelta:
		return event.NewResponseEvent(invID, author, &model.Response{
			Object:    model.ObjectTypeChatCompletionChunk,
			IsPartial: true,
			Choices: []model.Choice{{
				Index: 0,
				Delta: model.Message{
					Role:             model.RoleAssistant,
					ReasoningContent: p.Delta,
				},
			}},
		})

	case engine.ToolCallStarted:
		evt := event.NewResponseEvent(invID, author, &model.Response{
			Object: model.ObjectTypeChatCompletion,
			Choices: []model.Choice{{
				Index: 0,
				Message: model.Message{
					Role: model.RoleAssistant,
					ToolCalls: []model.ToolCall{{
						Type: "function",
						ID:   p.CallID,
						Function: model.FunctionDefinitionParam{
							Name:      p.Name,
							Arguments: []byte(p.Input),
						},
					}},
				},
			}},
		})
		attachExtension(evt, "cliagent.tool_started", p)
		return evt

	case engine.ToolCallFinished:
		content := string(p.Output)
		if p.Error != "" {
			content = p.Error
		}
		evt := event.NewResponseEvent(invID, author, &model.Response{
			Object: model.ObjectTypeToolResponse,
			Choices: []model.Choice{{
				Index: 0,
				Message: model.Message{
					Role:     model.RoleTool,
					ToolID:   p.CallID,
					ToolName: p.Name,
					Content:  content,
				},
			}},
		})
		attachExtension(evt, "cliagent.tool_finished", p)
		return evt

	case engine.UsageUpdated:
		evt := event.NewResponseEvent(invID, author, &model.Response{
			Object: model.ObjectTypeChatCompletionChunk,
			Usage: &model.Usage{
				PromptTokens:     int(p.Usage.InputTokens),
				CompletionTokens: int(p.Usage.OutputTokens),
				TotalTokens:      int(p.Usage.TotalTokens),
			},
		})
		attachExtension(evt, "cliagent.usage", p)
		return evt

	case engine.DecisionRequested:
		evt := event.NewResponseEvent(invID, author, &model.Response{
			Object: model.ObjectTypeChatCompletionChunk,
			Choices: []model.Choice{{
				Index: 0,
				Delta: model.Message{
					Role:    model.RoleAssistant,
					Content: fmt.Sprintf("[Approval Required: %s (%s)]", p.Request.Title, p.Request.ToolName),
				},
			}},
		})
		attachExtension(evt, "cliagent.decision_requested", p)
		return evt

	case engine.TurnTerminal:
		rsp := &model.Response{
			Object: model.ObjectTypeChatCompletion,
			Done:   true,
			Choices: []model.Choice{{
				Index: 0,
				Message: model.Message{
					Role:    model.RoleAssistant,
					Content: fullText,
				},
			}},
		}
		if p.Failure != nil {
			rsp.Object = model.ObjectTypeError
			rsp.Error = &model.ResponseError{
				Type:    string(p.Failure.Kind),
				Message: p.Failure.Message,
			}
		}
		evt := event.NewResponseEvent(invID, author, rsp)
		if p.Disposition == engine.DispositionReusable && p.Checkpoint != nil {
			if rawCP, err := p.Checkpoint.Marshal(); err == nil {
				evt.StateDelta = map[string][]byte{
					CheckpointStateKey(author): rawCP,
				}
			}
		}
		attachExtension(evt, "cliagent.terminal", p)
		return evt

	default:
		evt := event.New(invID, author)
		attachExtension(evt, "cliagent."+ev.Type, p)
		return evt
	}
}

func attachExtension(evt *event.Event, key string, v any) {
	if evt == nil {
		return
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return
	}
	if evt.Extensions == nil {
		evt.Extensions = make(map[string]json.RawMessage)
	}
	evt.Extensions[key] = raw
}
