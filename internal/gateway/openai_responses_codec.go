package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/ryanycheng/Syrogo/internal/config"
	"github.com/ryanycheng/Syrogo/internal/runtime"
	"github.com/ryanycheng/Syrogo/internal/semantic"
)

type openAIResponsesCodec struct{}

type openAIResponsesRequest struct {
	Model              string                `json:"model"`
	Input              json.RawMessage       `json:"input"`
	Instructions       string                `json:"instructions,omitempty"`
	Stream             bool                  `json:"stream"`
	PreviousResponseID string                `json:"previous_response_id,omitempty"`
	Tools              []openAIResponsesTool `json:"tools,omitempty"`
}

type openAIResponsesInputItem struct {
	ID      string                `json:"id,omitempty"`
	Type    string                `json:"type"`
	Role    string                `json:"role,omitempty"`
	Content json.RawMessage       `json:"content,omitempty"`
	CallID  string                `json:"call_id,omitempty"`
	Name    string                `json:"name,omitempty"`
	Input   json.RawMessage       `json:"input,omitempty"`
	Output  json.RawMessage       `json:"output,omitempty"`
	Status  string                `json:"status,omitempty"`
	Tools   []openAIResponsesTool `json:"tools,omitempty"`
}

type openAIResponsesContentPart struct {
	Type  string          `json:"type"`
	Text  string          `json:"text,omitempty"`
	Value json.RawMessage `json:"value,omitempty"`
	Raw   json.RawMessage `json:"-"`
}

func (p *openAIResponsesContentPart) UnmarshalJSON(data []byte) error {
	type alias openAIResponsesContentPart
	var decoded alias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*p = openAIResponsesContentPart(decoded)
	p.Raw = append(p.Raw[:0], data...)
	return nil
}

type openAIResponsesTool struct {
	Type        string                `json:"type,omitempty"`
	Name        string                `json:"name"`
	Description string                `json:"description"`
	Parameters  json.RawMessage       `json:"parameters,omitempty"`
	Format      json.RawMessage       `json:"format,omitempty"`
	Tools       []openAIResponsesTool `json:"tools,omitempty"`
	Raw         json.RawMessage       `json:"-"`
}

func (t *openAIResponsesTool) UnmarshalJSON(data []byte) error {
	t.Raw = append(t.Raw[:0], data...)
	type alias openAIResponsesTool
	var decoded alias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	t.Type = decoded.Type
	t.Name = decoded.Name
	t.Description = decoded.Description
	t.Parameters = append(t.Parameters[:0], decoded.Parameters...)
	t.Format = append(t.Format[:0], decoded.Format...)
	t.Tools = decoded.Tools
	return nil
}

type openAIResponsesSSEFrame struct {
	event   string
	payload any
}

func (openAIResponsesCodec) Handle(h *Handler, w http.ResponseWriter, r *http.Request, inbound config.InboundSpec, client config.ResolvedClientBinding, logger *slog.Logger) {
	if r.Method != http.MethodPost {
		logger.Warn("request rejected", slog.String("reason", "method not allowed"))
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		logger.Warn("request body read failed", slog.Any("error", err))
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}

	var req openAIResponsesRequest
	if err := json.Unmarshal(body, &req); err != nil {
		logger.Warn("request decode failed",
			slog.Any("error", err),
			slog.String("body_preview", previewBody(body)),
		)
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if req.Model == "" {
		logger.Warn("request validation failed", slog.String("reason", "model is required"))
		writeError(w, http.StatusBadRequest, "model is required")
		return
	}
	var snapErr error
	if traceInboundEnabled() {
		snapErr = writeInboundDebugSnapshot(inboundDebugSnapshot{
			Path:       r.URL.Path,
			Inbound:    inbound.Name,
			ClientTag:  client.Binding.Tag,
			ReceivedAt: time.Now().UTC().Format(time.RFC3339Nano),
			RawBody:    append(json.RawMessage(nil), body...),
			Parsed: map[string]any{
				"model":  req.Model,
				"stream": req.Stream,
				"input":  json.RawMessage(req.Input),
				"tools":  req.Tools,
			},
		})
	}
	if snapErr != nil {
		logger.Warn("inbound trace write failed", slog.Any("error", snapErr))
	}

	internalReq, err := buildRuntimeRequestFromResponses(req)
	if err != nil {
		logger.Warn("request normalize failed",
			slog.String("model", req.Model),
			slog.Any("error", err),
			slog.String("body_preview", previewBody(body)),
		)
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	plan, err := h.planRequest(r.Context(), internalReq, inbound, client)
	if err != nil {
		logger.Warn("request routing failed",
			slog.String("model", req.Model),
			slog.Any("error", err),
		)
		writeRoutingError(w, inbound.Protocol, err)
		return
	}
	logger.Info("request routed",
		slog.String("requested_model", req.Model),
		slog.String("planned_model", plannedModel(plan)),
		slog.String("matched_rule", plan.MatchedRule),
		slog.String("resolved_to", strings.Join(plan.ResolvedToTags, ",")),
		slog.Bool("stream", req.Stream),
	)

	if req.Stream {
		h.handleOpenAIResponsesStreaming(w, r, internalReq, plan, logger)
		return
	}

	resp, ok := dispatchOrWriteError(h, w, r, internalReq, plan, logger)
	if !ok {
		return
	}
	writeOpenAIResponsesResponse(w, resp)
}

func buildRuntimeRequestFromResponses(req openAIResponsesRequest) (runtime.Request, error) {
	semanticReq, err := buildSemanticRequestFromResponses(req)
	if err != nil {
		return runtime.Request{}, err
	}
	return lowerSemanticRequest(semanticReq), nil
}

func buildSemanticRequestFromResponses(req openAIResponsesRequest) (semantic.Request, error) {
	input, additionalTools, err := normalizeOpenAIResponsesAdditionalTools(req.Input)
	if err != nil {
		return semantic.Request{}, err
	}
	turns, err := parseOpenAIResponsesInput(input)
	if err != nil {
		return semantic.Request{}, err
	}
	turns = restoreResponsesInputNamespaceNames(turns, additionalTools)
	allTools := make([]openAIResponsesTool, 0, len(req.Tools)+len(additionalTools))
	allTools = append(allTools, req.Tools...)
	allTools = append(allTools, additionalTools...)
	tools, err := parseOpenAIResponsesTools(allTools)
	if err != nil {
		return semantic.Request{}, err
	}
	namespaces := make([]semantic.ToolNamespace, 0)
	for _, tool := range additionalTools {
		if tool.Type != "namespace" {
			continue
		}
		rawTools, marshalErr := json.Marshal(tool.Tools)
		if marshalErr != nil {
			return semantic.Request{}, fmt.Errorf("marshal namespace %q tools: %w", tool.Name, marshalErr)
		}
		raw, marshalErr := json.Marshal(tool)
		if marshalErr != nil {
			return semantic.Request{}, fmt.Errorf("marshal namespace %q: %w", tool.Name, marshalErr)
		}
		namespaces = append(namespaces, semantic.ToolNamespace{Name: tool.Name, Description: tool.Description, Tools: rawTools, Raw: raw})
	}
	semanticReq := semantic.Request{
		Model:          req.Model,
		Turns:          turns,
		Tools:          tools,
		ToolNamespaces: namespaces,
		Options: semantic.GenerateOptions{
			Stream:             req.Stream,
			PreviousResponseID: req.PreviousResponseID,
		},
	}
	if req.Instructions != "" {
		semanticReq.Instructions = []semantic.Segment{{Kind: semantic.SegmentText, Text: req.Instructions}}
	}
	return semanticReq, nil
}

func responseToolName(name string) string {
	if index := strings.Index(name, "__"); index > 0 {
		name = name[index+2:]
	}
	if index := strings.Index(name, "."); index > 0 {
		return name[index+1:]
	}
	return name
}

func chatToolName(namespace, name string) string {
	if namespace == "" {
		return name
	}
	return namespace + "__" + name
}

func restoreResponsesInputNamespaceNames(turns []semantic.Turn, tools []openAIResponsesTool) []semantic.Turn {
	nameMap := make(map[string]string)
	var walk func([]openAIResponsesTool, string)
	walk = func(items []openAIResponsesTool, prefix string) {
		for _, tool := range items {
			if tool.Type == "namespace" {
				next := tool.Name
				if prefix != "" {
					next = prefix + "." + next
				}
				walk(tool.Tools, next)
				continue
			}
			if prefix != "" {
				nameMap[tool.Name] = prefix + "." + tool.Name
			}
		}
	}
	walk(tools, "")
	for ti := range turns {
		for si := range turns[ti].Segments {
			segment := &turns[ti].Segments[si]
			if segment.ToolCall == nil || strings.Contains(segment.ToolCall.Name, ".") {
				continue
			}
			if mapped, ok := nameMap[segment.ToolCall.Name]; ok {
				segment.ToolCall.Name = mapped
			}
		}
	}
	return turns
}
func parseOpenAIResponsesTools(raw []openAIResponsesTool) ([]semantic.ToolDefinition, error) {
	return parseOpenAIResponsesToolsWithPrefix(raw, "")
}

func parseOpenAIResponsesToolsWithPrefix(raw []openAIResponsesTool, prefix string) ([]semantic.ToolDefinition, error) {
	tools := make([]semantic.ToolDefinition, 0, len(raw))
	for _, tool := range raw {
		if tool.Type == "namespace" {
			nestedPrefix := tool.Name
			if prefix != "" {
				nestedPrefix = prefix + "." + nestedPrefix
			}
			nested, err := parseOpenAIResponsesToolsWithPrefix(tool.Tools, nestedPrefix)
			if err != nil {
				return nil, err
			}
			tools = append(tools, nested...)
			continue
		}
		if prefix != "" {
			tool.Name = chatToolName(prefix, tool.Name)
		}
		if tool.Type == "" {
			tool.Type = "function"
		}
		if tool.Name == "" {
			if tool.Type == "function" || tool.Type == "custom" {
				return nil, fmt.Errorf("tool name is required")
			}
			tool.Name = tool.Type
		}
		inputSchema := json.RawMessage(`{}`)
		if len(tool.Parameters) > 0 {
			var schema any
			if err := json.Unmarshal(tool.Parameters, &schema); err != nil {
				return nil, fmt.Errorf("invalid tool parameters for %q: %w", tool.Name, err)
			}
			encoded, err := json.Marshal(schema)
			if err != nil {
				return nil, fmt.Errorf("marshal tool parameters for %q: %w", tool.Name, err)
			}
			inputSchema = encoded
		}
		toolDef := semantic.ToolDefinition{
			Type:        tool.Type,
			Name:        tool.Name,
			Description: tool.Description,
			InputSchema: inputSchema,
		}
		if len(tool.Raw) > 0 {
			toolDef.Raw = append(json.RawMessage(nil), tool.Raw...)
		} else if encoded, err := json.Marshal(tool); err == nil {
			toolDef.Raw = encoded
		}
		if tool.Type == "custom" {
			toolDef.Format = append(json.RawMessage(nil), tool.Format...)
		}
		tools = append(tools, toolDef)
	}
	return tools, nil
}

func normalizeOpenAIResponsesAdditionalTools(raw json.RawMessage) (json.RawMessage, []openAIResponsesTool, error) {
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return raw, nil, nil
	}

	var items []openAIResponsesInputItem
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, nil, fmt.Errorf("unsupported responses input")
	}
	if len(items) == 0 {
		return nil, nil, fmt.Errorf("input is required")
	}

	filtered := make([]openAIResponsesInputItem, 0, len(items))
	additionalTools := make([]openAIResponsesTool, 0)
	for _, item := range items {
		if item.Type == "additional_tools" {
			additionalTools = append(additionalTools, item.Tools...)
			continue
		}
		filtered = append(filtered, item)
	}
	encoded, err := json.Marshal(filtered)
	if err != nil {
		return nil, nil, fmt.Errorf("normalize responses input: %w", err)
	}
	return encoded, additionalTools, nil
}

func parseOpenAIResponsesInput(raw json.RawMessage) ([]semantic.Turn, error) {
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return []semantic.Turn{{Role: semantic.RoleUser, Segments: []semantic.Segment{{Kind: semantic.SegmentText, Text: text}}}}, nil
	}

	var items []openAIResponsesInputItem
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("unsupported responses input")
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("input is required")
	}

	turns := make([]semantic.Turn, 0, len(items))
	seenCalls := make(map[string]bool)
	seenResults := make(map[string]bool)
	pendingCallIDs := make(map[string][]string)
	pendingCustomCallIDs := make(map[string][]string)
	pendingCustomCallOrder := make([]string, 0)
	callItemIDs := make(map[string]string)
	for _, item := range items {
		switch item.Type {
		case "function_call":
			if item.CallID != "" {
				pendingCallIDs[item.Name] = append(pendingCallIDs[item.Name], item.CallID)
				if item.ID != "" {
					callItemIDs[item.ID] = item.CallID
				}
			}
		case "custom_tool_call":
			if item.CallID != "" {
				pendingCustomCallIDs[item.Name] = append(pendingCustomCallIDs[item.Name], item.CallID)
				pendingCustomCallOrder = append(pendingCustomCallOrder, item.CallID)
				if item.ID != "" {
					callItemIDs[item.ID] = item.CallID
				}
			}
		}
	}
	for _, item := range items {
		switch item.Type {
		case "message":
			segments, err := parseOpenAIResponsesMessageContent(item.Content)
			if err != nil {
				return nil, err
			}
			role := semantic.Role(item.Role)
			if role == "" {
				role = semantic.RoleUser
			}
			turns = append(turns, semantic.Turn{Role: role, Segments: segments})
		case "function_call":
			if item.CallID != "" && seenCalls[item.CallID] {
				continue
			}
			if item.CallID != "" {
				seenCalls[item.CallID] = true
			}
			turns = append(turns, semantic.Turn{Role: semantic.RoleAssistant, Segments: []semantic.Segment{{Kind: semantic.SegmentToolCall, ToolCall: &semantic.ToolCall{ID: item.CallID, Type: "function", Name: item.Name, Arguments: normalizedJSONOrRaw(item.Input)}}}})
		case "custom_tool_call":
			if item.CallID != "" && seenCalls[item.CallID] {
				continue
			}
			if item.CallID != "" {
				seenCalls[item.CallID] = true
			}
			var input string
			if err := json.Unmarshal(item.Input, &input); err != nil {
				return nil, fmt.Errorf("custom_tool_call.input must be string")
			}
			turns = append(turns, semantic.Turn{Role: semantic.RoleAssistant, Segments: []semantic.Segment{{Kind: semantic.SegmentToolCall, ToolCall: &semantic.ToolCall{ID: item.CallID, Type: "custom", Name: item.Name, Input: input}}}})
		case "function_call_output", "custom_tool_call_output":
			content, err := parseOpenAIResponsesFunctionOutput(item.Output)
			if err != nil {
				return nil, err
			}
			callID := item.CallID
			if mapped, ok := callItemIDs[callID]; ok {
				callID = mapped
			}
			if callID == "" && item.Type == "custom_tool_call_output" {
				if ids := pendingCustomCallIDs[item.Name]; len(ids) > 0 {
					callID = ids[0]
					pendingCustomCallIDs[item.Name] = ids[1:]
				} else if len(pendingCustomCallOrder) > 0 {
					callID = pendingCustomCallOrder[0]
					pendingCustomCallOrder = pendingCustomCallOrder[1:]
				}
			}
			if callID == "" {
				if ids := pendingCallIDs[item.Name]; len(ids) > 0 {
					callID = ids[0]
					pendingCallIDs[item.Name] = ids[1:]
				}
			}
			if callID == "" {
				if strings.HasPrefix(item.ID, "fco_") || strings.HasPrefix(item.ID, "ctco_") {
					continue
				}
				callID = item.ID
			}
			if callID == "" {
				return nil, fmt.Errorf("function_call_output.call_id is required")
			}
			if seenResults[callID] {
				continue
			}
			seenResults[callID] = true
			toolCallType := "function"
			if item.Type == "custom_tool_call_output" {
				toolCallType = "custom"
			}
			turns = append(turns, semantic.Turn{Role: semantic.RoleTool, Segments: []semantic.Segment{{Kind: semantic.SegmentToolResult, ToolResult: &semantic.ToolResult{
				ToolCallID:   callID,
				ToolCallType: toolCallType,
				Content:      content,
				IsError:      item.Status == "error",
			}}}})
		default:
			return nil, fmt.Errorf("unsupported responses input item type %q", item.Type)
		}
	}
	return turns, nil
}

func parseOpenAIResponsesMessageContent(raw json.RawMessage) ([]semantic.Segment, error) {
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return []semantic.Segment{{Kind: semantic.SegmentText, Text: text}}, nil
	}

	var parts []openAIResponsesContentPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, fmt.Errorf("unsupported responses message content")
	}
	if len(parts) == 0 {
		return nil, fmt.Errorf("message content must include at least one text part")
	}

	result := make([]semantic.Segment, 0, len(parts))
	for _, part := range parts {
		if part.Type == "input_text" || part.Type == "output_text" || part.Type == "text" {
			result = append(result, semantic.Segment{Kind: semantic.SegmentText, Text: part.Text})
			continue
		}
		if strings.HasPrefix(part.Type, "input_") || strings.HasPrefix(part.Type, "output_") {
			payload := part.Raw
			if len(payload) == 0 {
				payload = json.RawMessage(`{}`)
			}
			result = append(result, semantic.Segment{Kind: semantic.SegmentData, Data: &semantic.DataPart{Format: part.Type, Value: append(json.RawMessage(nil), payload...)}})
			continue
		}
		return nil, fmt.Errorf("unsupported responses content part type %q", part.Type)
	}
	return result, nil
}

func parseOpenAIResponsesFunctionOutput(raw json.RawMessage) ([]semantic.Segment, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return []semantic.Segment{{Kind: semantic.SegmentText, Text: text}}, nil
	}
	var parts []openAIResponsesContentPart
	if err := json.Unmarshal(raw, &parts); err == nil {
		segments := make([]semantic.Segment, 0, len(parts))
		for _, part := range parts {
			switch part.Type {
			case "output_text", "text", "input_text":
				segments = append(segments, semantic.Segment{Kind: semantic.SegmentText, Text: part.Text})
			case "json":
				payload := normalizedJSONOrRaw(part.Value)
				segments = append(segments, semantic.Segment{Kind: semantic.SegmentData, Data: &semantic.DataPart{Format: "json", Value: payload}})
			}
		}
		if len(segments) == 0 {
			return nil, fmt.Errorf("function_call_output.output must include at least one supported part")
		}
		return segments, nil
	}
	return nil, fmt.Errorf("unsupported function_call_output.output")
}

func writeOpenAIResponsesResponse(w http.ResponseWriter, resp runtime.Response) {
	output := buildOpenAIResponsesOutput(resp)
	body := map[string]any{
		"id":     resp.ID,
		"object": "response",
		"model":  resp.Model,
		"output": output,
	}
	if resp.Usage != nil {
		body["usage"] = map[string]any{
			"input_tokens":  resp.Usage.InputTokens,
			"output_tokens": resp.Usage.OutputTokens,
			"total_tokens":  resp.Usage.TotalTokens,
		}
	}
	writeJSON(w, http.StatusOK, body)
}

func buildOpenAIResponsesOutput(resp runtime.Response) []map[string]any {
	output := make([]map[string]any, 0, 1+len(resp.Message.ToolCalls))
	messageContent := make([]map[string]any, 0, len(resp.Message.Parts))
	for _, part := range resp.Message.Parts {
		switch part.Type {
		case runtime.ContentPartTypeText:
			messageContent = append(messageContent, map[string]any{
				"type": "output_text",
				"text": part.Text,
			})
		case runtime.ContentPartTypeJSON:
			var value any
			if err := json.Unmarshal(part.Data, &value); err != nil {
				value = string(part.Data)
			}
			messageContent = append(messageContent, map[string]any{
				"type":  "json",
				"value": value,
			})
		}
	}
	if len(messageContent) > 0 {
		output = append(output, map[string]any{
			"type":    "message",
			"role":    string(resp.Message.Role),
			"content": messageContent,
		})
	}
	for _, call := range resp.Message.ToolCalls {
		if call.Type == "custom" {
			output = append(output, map[string]any{
				"type":    "custom_tool_call",
				"call_id": call.ID,
				"name":    responseToolName(call.Name),
				"input":   call.Input,
			})
			continue
		}
		var input any
		if err := json.Unmarshal([]byte(call.Arguments), &input); err != nil {
			input = map[string]any{}
		}
		output = append(output, map[string]any{
			"type":    "function_call",
			"call_id": call.ID,
			"name":    responseToolName(call.Name),
			"input":   input,
		})
	}
	if len(output) == 0 {
		output = append(output, map[string]any{
			"type": "message",
			"role": string(resp.Message.Role),
			"content": []map[string]any{{
				"type": "output_text",
				"text": "",
			}},
		})
	}
	return output
}

func openAIResponsesStreamFrames(plan runtime.ExecutionPlan, events <-chan runtime.StreamEvent) []openAIResponsesSSEFrame {
	frames := make([]openAIResponsesSSEFrame, 0, 8)
	messageItemID := "msg_0"
	messageOutputIndex := 0
	toolOutputIndex := 1
	responseID := ""
	model := plannedModel(plan)
	role := string(runtime.MessageRoleAssistant)
	messageParts := make([]map[string]any, 0, 1)
	toolCalls := make([]runtime.ToolCall, 0)
	toolCallPositions := make(map[int]int)
	customToolInputs := make(map[int]string)
	customToolItemIDs := make(map[int]string)
	var usage *runtime.Usage
	sequence := 1
	currentTextIndex := -1
	currentText := ""

	appendFrame := func(event string, payload map[string]any) {
		payload["type"] = event
		payload["sequence_number"] = sequence
		sequence++
		frames = append(frames, openAIResponsesSSEFrame{event: event, payload: payload})
	}

	responseObject := func(status string, output []map[string]any, completed bool) map[string]any {
		body := map[string]any{
			"id":                   responseID,
			"object":               "response",
			"status":               status,
			"model":                model,
			"output":               output,
			"parallel_tool_calls":  true,
			"previous_response_id": nil,
			"tools":                []any{},
			"metadata":             map[string]any{},
		}
		if usage != nil {
			body["usage"] = map[string]any{
				"input_tokens":  usage.InputTokens,
				"output_tokens": usage.OutputTokens,
				"total_tokens":  usage.TotalTokens,
			}
		} else {
			body["usage"] = nil
		}
		if completed {
			body["completed_at"] = 0
		} else {
			body["completed_at"] = nil
		}
		return body
	}

	messageItem := func(status string) map[string]any {
		content := messageParts
		if len(content) == 0 {
			content = []map[string]any{{
				"type":        "output_text",
				"text":        "",
				"annotations": []any{},
			}}
		}
		return map[string]any{
			"id":      messageItemID,
			"status":  status,
			"type":    "message",
			"role":    role,
			"content": content,
		}
	}

	functionCallItem := func(call runtime.ToolCall, status string) map[string]any {
		itemType := "function_call"
		item := map[string]any{
			"id":      nonEmpty(call.ID, fmt.Sprintf("call_%d", len(toolCalls))),
			"status":  status,
			"type":    itemType,
			"call_id": call.ID,
			"name":    responseToolName(call.Name),
		}
		if call.Type == "custom" {
			item["type"] = "custom_tool_call"
			item["input"] = call.Input
			return item
		}
		item["arguments"] = call.Arguments
		return item
	}

	finalizeTextPart := func() {
		if currentTextIndex == -1 {
			return
		}
		textPart := messageParts[currentTextIndex]
		textPart["text"] = currentText
		appendFrame("response.output_text.done", map[string]any{
			"output_index":  messageOutputIndex,
			"item_id":       messageItemID,
			"content_index": currentTextIndex,
			"text":          currentText,
		})
		appendFrame("response.content_part.done", map[string]any{
			"output_index":  messageOutputIndex,
			"item_id":       messageItemID,
			"content_index": currentTextIndex,
			"part":          textPart,
		})
		currentTextIndex = -1
		currentText = ""
	}

	appendFrame("response.created", map[string]any{
		"response": responseObject("in_progress", []map[string]any{}, false),
	})
	appendFrame("response.in_progress", map[string]any{
		"response": responseObject("in_progress", []map[string]any{}, false),
	})

	for event := range events {
		if event.ResponseID != "" {
			responseID = event.ResponseID
		}
		if event.Model != "" {
			model = event.Model
		}
		if event.MessageRole != "" {
			role = string(event.MessageRole)
		}
		switch event.Type {
		case runtime.StreamEventMessageStart:
			appendFrame("response.output_item.added", map[string]any{
				"output_index": messageOutputIndex,
				"item": map[string]any{
					"id":      messageItemID,
					"status":  "in_progress",
					"type":    "message",
					"role":    role,
					"content": []map[string]any{},
				},
			})
		case runtime.StreamEventContentDelta:
			if event.Delta != nil {
				switch event.Delta.Type {
				case runtime.ContentPartTypeJSON:
					finalizeTextPart()
					var value any
					if err := json.Unmarshal(event.Delta.Data, &value); err != nil {
						value = string(event.Delta.Data)
					}
					contentIndex := len(messageParts)
					part := map[string]any{
						"type":  "json",
						"value": value,
					}
					messageParts = append(messageParts, part)
					appendFrame("response.content_part.added", map[string]any{
						"output_index":  messageOutputIndex,
						"item_id":       messageItemID,
						"content_index": contentIndex,
						"part":          part,
					})
					appendFrame("response.content_part.done", map[string]any{
						"output_index":  messageOutputIndex,
						"item_id":       messageItemID,
						"content_index": contentIndex,
						"part":          part,
					})
				default:
					if currentTextIndex == -1 {
						currentTextIndex = len(messageParts)
						currentText = ""
						part := map[string]any{
							"type":        "output_text",
							"text":        "",
							"annotations": []any{},
						}
						messageParts = append(messageParts, part)
						appendFrame("response.content_part.added", map[string]any{
							"output_index":  messageOutputIndex,
							"item_id":       messageItemID,
							"content_index": currentTextIndex,
							"part":          part,
						})
					}
					currentText += event.Delta.Text
					appendFrame("response.output_text.delta", map[string]any{
						"output_index":  messageOutputIndex,
						"item_id":       messageItemID,
						"content_index": currentTextIndex,
						"delta":         event.Delta.Text,
					})
				}
			}
			if event.ToolCall != nil {
				finalizeTextPart()
				call := *event.ToolCall
				if position, ok := toolCallPositions[event.ToolCallIndex]; ok {
					toolCalls[position].Arguments = call.Arguments
					if call.Type == "custom" && call.Input != "" && customToolInputs[event.ToolCallIndex] != call.Input {
						customToolInputs[event.ToolCallIndex] = call.Input
						appendFrame("response.custom_tool_call_input.delta", map[string]any{
							"output_index": toolOutputIndex + event.ToolCallIndex,
							"item_id":      nonEmpty(call.ID, fmt.Sprintf("call_%d", event.ToolCallIndex)),
							"delta":        call.Input,
						})
					}
					if call.Type == "custom" {
						toolCalls[position].Input = call.Input
					}
					if call.ID != "" {
						toolCalls[position].ID = call.ID
					}
					continue
				}
				toolCallPositions[event.ToolCallIndex] = len(toolCalls)
				toolCalls = append(toolCalls, call)
				itemID := nonEmpty(call.ID, fmt.Sprintf("call_%d", event.ToolCallIndex))
				item := map[string]any{
					"id":      itemID,
					"status":  "in_progress",
					"type":    "function_call",
					"call_id": call.ID,
					"name":    responseToolName(call.Name),
				}
				if call.Type == "custom" {
					item["type"] = "custom_tool_call"
					item["input"] = call.Input
				} else {
					item["arguments"] = ""
				}
				customToolItemIDs[event.ToolCallIndex] = itemID
				appendFrame("response.output_item.added", map[string]any{
					"output_index": toolOutputIndex + event.ToolCallIndex,
					"item":         item,
				})
				if call.Type == "custom" {
					if call.Input != "" {
						customToolInputs[event.ToolCallIndex] += call.Input
						appendFrame("response.custom_tool_call_input.delta", map[string]any{
							"output_index": toolOutputIndex + event.ToolCallIndex,
							"item_id":      itemID,
							"delta":        call.Input,
						})
					}
				} else {
					appendFrame("response.function_call_arguments.done", map[string]any{
						"output_index": toolOutputIndex + event.ToolCallIndex,
						"item_id":      itemID,
						"name":         call.Name,
						"arguments":    call.Arguments,
					})
				}

				if call.Type != "custom" {
					appendFrame("response.output_item.done", map[string]any{
						"output_index": toolOutputIndex + event.ToolCallIndex,
						"item":         functionCallItem(call, "completed"),
					})
				}
			}
		case runtime.StreamEventUsage:
			if event.Usage != nil {
				usage = event.Usage
				appendFrame("response.usage", map[string]any{
					"usage": map[string]any{
						"input_tokens":  event.Usage.InputTokens,
						"output_tokens": event.Usage.OutputTokens,
						"total_tokens":  event.Usage.TotalTokens,
					},
				})
			}
		case runtime.StreamEventMessageEnd:
			finalizeTextPart()
			output := make([]map[string]any, 0, 1+len(toolCalls))
			if len(messageParts) > 0 || len(toolCalls) == 0 {
				output = append(output, messageItem("completed"))
			}
			for index, call := range toolCalls {
				if call.Type == "custom" {
					call.Input = customToolInputs[index]
					toolCalls[index] = call
					appendFrame("response.custom_tool_call_input.done", map[string]any{
						"output_index": toolOutputIndex + index,
						"item_id":      customToolItemIDs[index],
						"input":        customToolInputs[index],
					})
				}
				output = append(output, functionCallItem(call, "completed"))
				appendFrame("response.output_item.done", map[string]any{
					"output_index": toolOutputIndex + index,
					"item":         functionCallItem(call, "completed"),
				})
			}
			appendFrame("response.output_item.done", map[string]any{
				"output_index": messageOutputIndex,
				"item":         messageItem("completed"),
			})
			appendFrame("response.completed", map[string]any{
				"response": responseObject("completed", output, true),
			})
		case runtime.StreamEventError:
			message := "stream error"
			if event.Err != nil {
				message = event.Err.Error()
			}
			appendFrame("error", map[string]any{"message": message})
		}
	}

	return frames
}
