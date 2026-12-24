package provider

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ryanycheng/Syrogo/internal/runtime"
)

type openAIChatMessage struct {
	Role             string           `json:"role"`
	Content          string           `json:"content,omitempty"`
	ReasoningContent string           `json:"reasoning_content,omitempty"`
	ToolCalls        []openAIToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string           `json:"tool_call_id,omitempty"`
	Status           string           `json:"status,omitempty"`
}

type openAIChatRequest struct {
	Model      string                 `json:"model"`
	Messages   []openAIChatMessage    `json:"messages"`
	MaxTokens  int                    `json:"max_tokens,omitempty"`
	Tools      []openAIToolDefinition `json:"tools,omitempty"`
	ToolChoice json.RawMessage        `json:"tool_choice,omitempty"`
}

type openAIToolDefinition struct {
	Type     string                   `json:"type"`
	Function openAIToolSpecDefinition `json:"function"`
}

type openAIToolSpecDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

type openAIToolCall struct {
	ID       string                 `json:"id,omitempty"`
	Type     string                 `json:"type"`
	Function openAIToolCallFunction `json:"function"`
}

type openAIToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type openAIChatResponseEnvelope struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Model   string `json:"model"`
	Choices []struct {
		FinishReason string            `json:"finish_reason"`
		Message      openAIChatMessage `json:"message"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		TotalTokens         int `json:"total_tokens"`
		PromptTokensDetails *struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details,omitempty"`
	} `json:"usage,omitempty"`
}

func encodeOpenAIChatToolName(name string) string {
	if index := strings.Index(name, "."); index > 0 {
		return name[:index] + "__" + name[index+1:]
	}
	return name
}

func openAIChatCustomToolSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"input":{"type":"string"}},"required":["input"],"additionalProperties":false}`)
}

func marshalOpenAIChatCustomToolInput(input string) string {
	data, err := json.Marshal(map[string]string{"input": input})
	if err != nil {
		return `{"input":""}`
	}
	return string(data)
}

func unmarshalOpenAIChatCustomToolInput(arguments string) string {
	input, ok := parseOpenAIChatCustomToolInput(arguments)
	if ok {
		return input
	}
	return arguments
}

func parseOpenAIChatCustomToolInput(arguments string) (string, bool) {
	var wrapper struct {
		Input string `json:"input"`
	}
	if err := json.Unmarshal([]byte(arguments), &wrapper); err != nil {
		return "", false
	}
	return wrapper.Input, true
}
func encodeOpenAIChatRequest(req runtime.Request) any {
	messages := make([]openAIChatMessage, 0, len(req.Messages)+1)
	if req.System != "" {
		messages = append(messages, openAIChatMessage{
			Role:    string(runtime.MessageRoleSystem),
			Content: req.System,
		})
	}
	for _, msg := range req.Messages {
		content := joinedTextParts(msg)
		if msg.Role == runtime.MessageRoleTool {
			content = joinedToolResultParts(msg)
		}
		encoded := openAIChatMessage{
			Role:       string(msg.Role),
			Content:    content,
			ToolCallID: msg.ToolCallID,
		}
		if msg.Role == runtime.MessageRoleTool && msg.ToolResultIsError {
			encoded.Status = "error"
		}
		if len(msg.ToolCalls) > 0 {
			encoded.ToolCalls = make([]openAIToolCall, 0, len(msg.ToolCalls))
			for _, call := range msg.ToolCalls {
				arguments := call.Arguments
				if call.Type == "custom" {
					arguments = marshalOpenAIChatCustomToolInput(call.Input)
				}
				encoded.ToolCalls = append(encoded.ToolCalls, openAIToolCall{
					ID:   call.ID,
					Type: "function",
					Function: openAIToolCallFunction{
						Name:      encodeOpenAIChatToolName(call.Name),
						Arguments: arguments,
					},
				})
			}
		}
		messages = append(messages, encoded)
	}

	payload := openAIChatRequest{
		Model:    req.Model,
		Messages: messages,
	}
	if req.MaxTokens > 0 {
		payload.MaxTokens = req.MaxTokens
	}
	if len(req.Tools) > 0 {
		payload.Tools = make([]openAIToolDefinition, 0, len(req.Tools))
		for _, tool := range req.Tools {
			if shouldDropOpenAIChatTool(tool) {
				continue
			}
			parameters := normalizedToolSchema(tool.InputSchema)
			if tool.Type == "custom" {
				parameters = openAIChatCustomToolSchema()
			}
			payload.Tools = append(payload.Tools, openAIToolDefinition{
				Type: "function",
				Function: openAIToolSpecDefinition{
					Name:        encodeOpenAIChatToolName(tool.Name),
					Description: tool.Description,
					Parameters:  parameters,
				},
			})
		}
		if len(payload.Tools) > 0 {
			if len(req.ToolChoice) > 0 {
				payload.ToolChoice = append(json.RawMessage(nil), req.ToolChoice...)
			} else {
				payload.ToolChoice = json.RawMessage(`"auto"`)
			}
		}
	}
	return payload
}

func shouldDropOpenAIChatTool(tool runtime.ToolDefinition) bool {
	var schema map[string]any
	if len(tool.InputSchema) > 0 && json.Unmarshal(tool.InputSchema, &schema) == nil {
		if kind, _ := schema["type"].(string); kind != "" && kind != "object" {
			return true
		}
	}

	return false
}

func decodeOpenAIChatToolName(name string) string {
	if index := strings.Index(name, "__"); index > 0 {
		return name[:index] + "." + name[index+2:]
	}
	return name
}
func decodeOpenAIChatResponse(resp openAIChatResponseEnvelope) (runtime.Response, error) {
	if len(resp.Choices) == 0 {
		return runtime.Response{}, NewFatalError(fmt.Errorf("upstream response missing choices"))
	}

	message := runtime.Message{Role: runtime.MessageRole(resp.Choices[0].Message.Role)}
	text := resp.Choices[0].Message.Content
	if text == "" {
		text = resp.Choices[0].Message.ReasoningContent
	}
	if text != "" {
		message.Parts = []runtime.ContentPart{{
			Type: runtime.ContentPartTypeText,
			Text: text,
		}}
	}
	if len(resp.Choices[0].Message.ToolCalls) > 0 {
		message.ToolCalls = make([]runtime.ToolCall, 0, len(resp.Choices[0].Message.ToolCalls))
		for _, call := range resp.Choices[0].Message.ToolCalls {
			callType := "function"
			input := ""
			if strings.HasSuffix(call.Function.Name, "__exec") {
				callType = "custom"
				input = unmarshalOpenAIChatCustomToolInput(call.Function.Arguments)
			}
			message.ToolCalls = append(message.ToolCalls, runtime.ToolCall{
				ID:        call.ID,
				Type:      callType,
				Name:      decodeOpenAIChatToolName(call.Function.Name),
				Arguments: call.Function.Arguments,
				Input:     input,
			})
		}
	}
	if len(message.Parts) == 0 && len(message.ToolCalls) == 0 {
		return runtime.Response{}, NewFatalError(fmt.Errorf("upstream returned no content and no tool calls"))
	}

	finishReason := runtime.FinishReasonStop
	if len(message.ToolCalls) > 0 {
		finishReason = runtime.FinishReasonToolUse
	}
	switch resp.Choices[0].FinishReason {
	case "tool_calls", "function_call":
		finishReason = runtime.FinishReasonToolUse
	case "length":
		finishReason = runtime.FinishReasonLength
	case "stop", "", "content_filter":
		if len(message.ToolCalls) == 0 {
			finishReason = runtime.FinishReasonStop
		}
	}

	return runtime.Response{
		ID:           resp.ID,
		Object:       resp.Object,
		Model:        resp.Model,
		FinishReason: finishReason,
		Message:      message,
		Usage:        usageFromOpenAIChatEnvelope(resp),
	}, nil
}

func usageFromOpenAIChatEnvelope(resp openAIChatResponseEnvelope) *runtime.Usage {
	if resp.Usage == nil {
		return nil
	}
	cachedTokens := 0
	if resp.Usage.PromptTokensDetails != nil {
		cachedTokens = resp.Usage.PromptTokensDetails.CachedTokens
	}
	return &runtime.Usage{
		InputTokens:           resp.Usage.PromptTokens,
		OutputTokens:          resp.Usage.CompletionTokens,
		CachedInputReadTokens: cachedTokens,
		TotalTokens:           resp.Usage.TotalTokens,
		Source:                runtime.UsageSourceProvider,
	}
}
