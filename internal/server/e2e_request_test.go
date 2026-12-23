package server

import (
	"io"
	"strings"
	"testing"
)

// TestE2E_NoSessionHeader confirms /v1/messages serves requests that omit the
// X-Claude-Code-Session-Id header, falling back to a generated conversation id.
func TestE2E_NoSessionHeader(t *testing.T) {
	client := &capturingClient{events: []any{"assistantResponseEvent", mustJSON(map[string]string{"content": "ok"})}}

	srv := newE2EServer(t, client)
	defer srv.Close()

	resp := postMessagesNoSession(t, srv.URL, `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	defer func() { _ = resp.Body.Close() }()

	requireStatus(t, resp, 200)
	requireCaptured(t, client)
	if client.captured.ConversationState.ConversationID == "" {
		t.Fatal("expected a generated conversation id, got empty")
	}
}

func TestE2E_ToolUseFlow(t *testing.T) {
	toolEvent := mustJSON(map[string]any{
		"name":      "get_weather",
		"toolUseId": "tool_1",
		"input":     map[string]string{"city": "Tokyo"},
		"stop":      true,
	})
	client := &capturingClient{events: []any{"toolUseEvent", toolEvent}}

	srv := newE2EServer(t, client)
	defer srv.Close()

	reqBody := `{
		"model":"claude-sonnet-4-6",
		"messages":[
			{"role":"user","content":"What is the weather?"},
			{"role":"assistant","content":[{"type":"tool_use","id":"tool_1","name":"get_weather","input":{"city":"Tokyo"}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"tool_1","content":"Sunny, 25C"}]}
		],
		"tools":[{"name":"get_weather","description":"Get weather","input_schema":{"type":"object","properties":{"city":{"type":"string"}}}}],
		"stream":false
	}`
	resp := postMessages(t, srv.URL, reqBody)
	defer func() { _ = resp.Body.Close() }()

	requireStatus(t, resp, 200)
	requireCaptured(t, client)

	ctx := client.captured.ConversationState.CurrentMessage.UserInputMessage.UserInputMessageContext
	if ctx == nil {
		t.Fatal("no context")
	}
	if len(ctx.ToolResults) == 0 {
		t.Fatal("no tool results")
	}
	if ctx.ToolResults[0].ToolUseID != "tool_1" {
		t.Fatalf("toolUseId = %q", ctx.ToolResults[0].ToolUseID)
	}
}

func TestE2E_ToolResultOnly(t *testing.T) {
	p1 := mustJSON(map[string]string{"content": "ok"})
	client := &capturingClient{events: []any{"assistantResponseEvent", p1}}

	srv := newE2EServer(t, client)
	defer srv.Close()

	reqBody := `{
		"model":"claude-sonnet-4-6",
		"messages":[
			{"role":"user","content":"hello"},
			{"role":"assistant","content":"I will help"}
		],
		"stream":false
	}`
	resp := postMessages(t, srv.URL, reqBody)
	defer func() { _ = resp.Body.Close() }()

	requireStatus(t, resp, 200)
	requireCaptured(t, client)

	content := client.captured.ConversationState.CurrentMessage.UserInputMessage.Content
	if !strings.Contains(content, "Continue") {
		t.Fatalf("expected Continue, got %q", content)
	}
}

func TestE2E_EffortNative_NoXMLInjection(t *testing.T) {
	p1 := mustJSON(map[string]string{"content": "result"})
	client := &capturingClient{events: []any{"assistantResponseEvent", p1}}

	srv := newE2EServer(t, client)
	defer srv.Close()

	// opus-4.8 supports effort; output_config.effort travels natively.
	resp := postMessages(t, srv.URL, `{"model":"claude-opus-4-8","messages":[{"role":"user","content":"think about this"}],"output_config":{"effort":"xhigh"},"stream":false}`)
	defer func() { _ = resp.Body.Close() }()

	requireStatus(t, resp, 200)
	requireCaptured(t, client)

	content := client.captured.ConversationState.CurrentMessage.UserInputMessage.Content
	// No XML injection — content is the verbatim user text.
	if strings.Contains(content, "<thinking_mode>") || strings.Contains(content, "<max_thinking_length>") {
		t.Fatalf("content must not contain thinking XML: %q", content)
	}
	if content != "think about this" {
		t.Fatalf("content = %q, want verbatim user text", content)
	}
	// Effort is forwarded via additionalModelRequestFields.
	amrf := client.captured.AdditionalModelRequestFields
	if amrf == nil || amrf.OutputConfig == nil {
		t.Fatal("expected additionalModelRequestFields.output_config to be forwarded")
	}
	if amrf.OutputConfig.Effort != "xhigh" {
		t.Fatalf("effort = %q, want xhigh", amrf.OutputConfig.Effort)
	}
}

// TestE2E_ThinkingNative verifies that thinking reaches Kiro as its own field.
// Effort alone leaves reasoning off on several models (claude-sonnet-5 among
// them), and without an explicit effort the backend's per-model default applies.
func TestE2E_ThinkingNative(t *testing.T) {
	tests := []struct {
		name  string
		model string
		extra string
		want  string // JSON of additionalModelRequestFields
	}{
		{
			name:  "enabled without effort",
			model: "claude-sonnet-5",
			extra: `"thinking":{"type":"enabled","budget_tokens":1024}`,
			want:  `{"thinking":{"type":"adaptive"}}`,
		},
		{
			name:  "adaptive with effort and display",
			model: "claude-sonnet-5",
			extra: `"thinking":{"type":"adaptive","display":"summarized"},"output_config":{"effort":"high"}`,
			want:  `{"output_config":{"effort":"high"},"thinking":{"type":"adaptive","display":"summarized"}}`,
		},
		{
			name:  "disabled",
			model: "claude-sonnet-5",
			extra: `"thinking":{"type":"disabled"}`,
			want:  `{"thinking":{"type":"disabled"}}`,
		},
		{
			name:  "disabled on a model that always thinks",
			model: "claude-opus-5-5",
			extra: `"thinking":{"type":"disabled"}`,
			want:  `null`,
		},
		{
			name:  "server tool path",
			model: "claude-sonnet-5",
			extra: `"thinking":{"type":"adaptive"},"tools":[{"type":"advisor_20260301","name":"advisor","model":"claude-opus-5"}]`,
			want:  `{"thinking":{"type":"adaptive"}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &capturingClient{events: textEvents("ok")}
			srv := newE2EServer(t, client)
			defer srv.Close()

			resp := postMessages(t, srv.URL, `{"model":"`+tt.model+`","messages":[{"role":"user","content":"hi"}],"stream":false,`+tt.extra+`}`)
			defer func() { _ = resp.Body.Close() }()
			requireStatus(t, resp, 200)
			requireCaptured(t, client)

			if got := string(mustJSON(client.captured.AdditionalModelRequestFields)); got != tt.want {
				t.Errorf("additionalModelRequestFields = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestE2E_EnvStateFromSystemPrompt(t *testing.T) {
	p1 := mustJSON(map[string]string{"content": "ok"})
	client := &capturingClient{events: []any{"assistantResponseEvent", p1}}

	srv := newE2EServer(t, client)
	defer srv.Close()

	// System prompt carries a Claude Code <env> block.
	reqBody := `{
		"model":"claude-sonnet-4-6",
		"system":"You are Claude Code.\n<env>\nWorking directory: /tmp/proj\nPlatform: darwin\n</env>",
		"messages":[{"role":"user","content":"hi"}],
		"stream":false
	}`
	resp := postMessages(t, srv.URL, reqBody)
	defer func() { _ = resp.Body.Close() }()

	requireStatus(t, resp, 200)
	requireCaptured(t, client)

	ctx := client.captured.ConversationState.CurrentMessage.UserInputMessage.UserInputMessageContext
	if ctx == nil || ctx.EnvState == nil {
		t.Fatal("expected envState forwarded on current message")
	}
	if ctx.EnvState.OperatingSystem != "macos" {
		t.Fatalf("operatingSystem = %q, want macos", ctx.EnvState.OperatingSystem)
	}
	if ctx.EnvState.CurrentWorkingDirectory != "/tmp/proj" {
		t.Fatalf("currentWorkingDirectory = %q, want /tmp/proj", ctx.EnvState.CurrentWorkingDirectory)
	}
}

func TestE2E_ThinkingMode_Native(t *testing.T) {
	p1 := mustJSON(map[string]any{"text": "Let me think...", "signature": "sig123"})
	p2 := mustJSON(map[string]string{"content": "The answer is 42"})
	client := &capturingClient{events: []any{"reasoningContentEvent", p1, "assistantResponseEvent", p2}}

	srv := newE2EServer(t, client)
	defer srv.Close()

	resp := postMessages(t, srv.URL, `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	defer func() { _ = resp.Body.Close() }()

	body, _ := io.ReadAll(resp.Body)
	sseBody := string(body)
	if !strings.Contains(sseBody, `"thinking"`) {
		t.Error("missing thinking block type")
	}
	if !strings.Contains(sseBody, `"thinking_delta"`) {
		t.Error("missing thinking_delta")
	}
	if !strings.Contains(sseBody, `"sig123"`) {
		t.Error("missing signature in SSE")
	}
}

func TestE2E_SystemPromptPlacement(t *testing.T) {
	p1 := mustJSON(map[string]string{"content": "ok"})
	client := &capturingClient{events: []any{"assistantResponseEvent", p1}}

	srv := newE2EServer(t, client)
	defer srv.Close()

	reqBody := `{
		"model":"claude-sonnet-4-6",
		"system":"You are helpful.",
		"messages":[
			{"role":"user","content":"first"},
			{"role":"assistant","content":"reply"},
			{"role":"user","content":"second"}
		],
		"stream":false
	}`
	resp := postMessages(t, srv.URL, reqBody)
	defer func() { _ = resp.Body.Close() }()

	requireCaptured(t, client)

	history := client.captured.ConversationState.History
	if len(history) < 3 {
		t.Fatalf("expected at least 3 history entries, got %d", len(history))
	}
	// history[0] = system prompt user, history[1] = synthetic ack, history[2] = original "first"
	firstUser := history[0].UserInputMessage
	if firstUser == nil {
		t.Fatal("first history entry is not user")
	}
	if !strings.Contains(firstUser.Content, "You are helpful.") {
		t.Fatalf("system not in first history user: %q", firstUser.Content)
	}
	origUser := history[2].UserInputMessage
	if origUser == nil {
		t.Fatal("history[2] should be user")
	}
	if !strings.Contains(origUser.Content, "first") {
		t.Fatalf("original content missing: %q", origUser.Content)
	}
}

func TestE2E_SystemPromptArray_CacheControl(t *testing.T) {
	p1 := mustJSON(map[string]string{"content": "ok"})
	client := &capturingClient{events: []any{"assistantResponseEvent", p1}}

	srv := newE2EServer(t, client)
	defer srv.Close()

	reqBody := `{
		"model":"claude-sonnet-4-6",
		"system":[{"type":"text","text":"System A","cache_control":{"type":"ephemeral"}},{"type":"text","text":"System B"}],
		"messages":[{"role":"user","content":"hi"}],
		"stream":false
	}`
	resp := postMessages(t, srv.URL, reqBody)
	defer func() { _ = resp.Body.Close() }()

	requireCaptured(t, client)

	// System prompt is now in history[0], not currentMessage
	cs := client.captured.ConversationState
	if len(cs.History) < 1 {
		t.Fatal("expected history entries")
	}
	sysContent := cs.History[0].UserInputMessage.Content
	if !strings.Contains(sysContent, "System A") || !strings.Contains(sysContent, "System B") {
		t.Fatalf("system blocks missing from history[0]: %q", sysContent)
	}
}

func TestE2E_MultiTurnConversation(t *testing.T) {
	p1 := mustJSON(map[string]string{"content": "ok"})
	client := &capturingClient{events: []any{"assistantResponseEvent", p1}}

	srv := newE2EServer(t, client)
	defer srv.Close()

	reqBody := `{
		"model":"claude-sonnet-4-6",
		"messages":[
			{"role":"user","content":"turn 1"},
			{"role":"assistant","content":"reply 1"},
			{"role":"user","content":"turn 2"},
			{"role":"assistant","content":"reply 2"},
			{"role":"user","content":"turn 3"}
		],
		"stream":false
	}`
	resp := postMessages(t, srv.URL, reqBody)
	defer func() { _ = resp.Body.Close() }()

	requireCaptured(t, client)

	history := client.captured.ConversationState.History
	if len(history) != 4 {
		t.Fatalf("history len = %d, want 4", len(history))
	}
	current := client.captured.ConversationState.CurrentMessage.UserInputMessage.Content
	if !strings.Contains(current, "turn 3") {
		t.Fatalf("currentMessage = %q", current)
	}
}

func TestE2E_ImageInput(t *testing.T) {
	p1 := mustJSON(map[string]string{"content": "I see an image"})
	client := &capturingClient{events: []any{"assistantResponseEvent", p1}}

	srv := newE2EServer(t, client)
	defer srv.Close()

	reqBody := `{
		"model":"claude-sonnet-4-6",
		"messages":[{"role":"user","content":[
			{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBOR"}},
			{"type":"text","text":"describe this"}
		]}],
		"stream":false
	}`
	resp := postMessages(t, srv.URL, reqBody)
	defer func() { _ = resp.Body.Close() }()

	requireStatus(t, resp, 200)
	requireCaptured(t, client)

	images := client.captured.ConversationState.CurrentMessage.UserInputMessage.Images
	if len(images) == 0 {
		t.Fatal("no images in payload")
	}
	if images[0].Format != "png" {
		t.Fatalf("format = %q, want png", images[0].Format)
	}
}

func TestE2E_ImageURL_Skip(t *testing.T) {
	p1 := mustJSON(map[string]string{"content": "ok"})
	client := &capturingClient{events: []any{"assistantResponseEvent", p1}}

	srv := newE2EServer(t, client)
	defer srv.Close()

	reqBody := `{
		"model":"claude-sonnet-4-6",
		"messages":[{"role":"user","content":[
			{"type":"image","source":{"type":"url","url":"https://example.com/img.png"}},
			{"type":"text","text":"describe"}
		]}],
		"stream":false
	}`
	resp := postMessages(t, srv.URL, reqBody)
	defer func() { _ = resp.Body.Close() }()

	requireStatus(t, resp, 200)
	requireCaptured(t, client)

	images := client.captured.ConversationState.CurrentMessage.UserInputMessage.Images
	if len(images) != 0 {
		t.Fatalf("URL image should be skipped, got %d images", len(images))
	}
}

func TestE2E_CacheControl(t *testing.T) {
	p1 := mustJSON(map[string]string{"content": "ok"})
	client := &capturingClient{events: []any{"assistantResponseEvent", p1}}

	srv := newE2EServer(t, client)
	defer srv.Close()

	reqBody := `{
		"model":"claude-sonnet-4-6",
		"messages":[
			{"role":"user","content":[{"type":"text","text":"cached msg","cache_control":{"type":"ephemeral"}}]},
			{"role":"assistant","content":"reply"},
			{"role":"user","content":"next"}
		],
		"tools":[{"name":"my_tool","description":"A tool","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral"}}],
		"stream":false
	}`
	resp := postMessages(t, srv.URL, reqBody)
	defer func() { _ = resp.Body.Close() }()

	requireStatus(t, resp, 200)
	requireCaptured(t, client)

	ctx := client.captured.ConversationState.CurrentMessage.UserInputMessage.UserInputMessageContext
	if ctx == nil {
		t.Fatal("no context")
	}
	hasCachePoint := false
	for _, te := range ctx.Tools {
		if te.CachePoint != nil {
			hasCachePoint = true
			break
		}
	}
	if !hasCachePoint {
		t.Fatal("no cache point in tools")
	}
}

func TestE2E_LongToolDescription(t *testing.T) {
	p1 := mustJSON(map[string]string{"content": "ok"})
	client := &capturingClient{events: []any{"assistantResponseEvent", p1}}

	srv := newE2EServer(t, client)
	defer srv.Close()

	longDesc := strings.Repeat("x", 50001)
	reqBody := `{
		"model":"claude-sonnet-4-6",
		"messages":[{"role":"user","content":"hi"}],
		"tools":[{"name":"big_tool","description":"` + longDesc + `","input_schema":{"type":"object"}}],
		"stream":false
	}`
	resp := postMessages(t, srv.URL, reqBody)
	defer func() { _ = resp.Body.Close() }()

	requireStatus(t, resp, 200)
	requireCaptured(t, client)

	tools := client.captured.ConversationState.CurrentMessage.UserInputMessage.UserInputMessageContext.Tools
	if len(tools) == 0 {
		t.Fatal("expected tools in payload")
	}
	if tools[0].ToolSpecification.Description != longDesc {
		t.Fatal("long description should be kept as-is in tool spec")
	}
}

func TestE2E_SchemaSanitization(t *testing.T) {
	p1 := mustJSON(map[string]string{"content": "ok"})
	client := &capturingClient{events: []any{"assistantResponseEvent", p1}}

	srv := newE2EServer(t, client)
	defer srv.Close()

	reqBody := `{
		"model":"claude-sonnet-4-6",
		"messages":[{"role":"user","content":"hi"}],
		"tools":[{"name":"my_tool","description":"A tool","input_schema":{"type":"object","properties":{"x":{"type":"string"}},"additionalProperties":false}}],
		"stream":false
	}`
	resp := postMessages(t, srv.URL, reqBody)
	defer func() { _ = resp.Body.Close() }()

	requireStatus(t, resp, 200)
	requireCaptured(t, client)

	ctx := client.captured.ConversationState.CurrentMessage.UserInputMessage.UserInputMessageContext
	if ctx == nil || len(ctx.Tools) == 0 {
		t.Fatal("no tools")
	}
	spec := ctx.Tools[0].ToolSpecification
	if spec == nil {
		t.Fatal("no tool specification")
	}
	if _, ok := spec.InputSchema.JSON["additionalProperties"]; ok {
		t.Fatal("additionalProperties should be removed")
	}
}

func TestE2E_ToolNameShortening(t *testing.T) {
	p1 := mustJSON(map[string]string{"content": "ok"})
	client := &capturingClient{events: []any{"assistantResponseEvent", p1}}

	srv := newE2EServer(t, client)
	defer srv.Close()

	longName := strings.Repeat("a", 65)
	reqBody := `{
		"model":"claude-sonnet-4-6",
		"messages":[{"role":"user","content":"hi"}],
		"tools":[{"name":"` + longName + `","description":"A tool","input_schema":{"type":"object"}}],
		"stream":false
	}`
	resp := postMessages(t, srv.URL, reqBody)
	defer func() { _ = resp.Body.Close() }()

	requireStatus(t, resp, 200)
	requireCaptured(t, client)

	tools := client.captured.ConversationState.CurrentMessage.UserInputMessage.UserInputMessageContext.Tools
	if len(tools) == 0 {
		t.Fatal("expected tools in payload")
	}
	if len(tools[0].ToolSpecification.Name) > 64 {
		t.Fatalf("tool name should be shortened, got %d chars", len(tools[0].ToolSpecification.Name))
	}
}

func TestE2E_MessageNormalization(t *testing.T) {
	p1 := mustJSON(map[string]string{"content": "ok"})
	client := &capturingClient{events: []any{"assistantResponseEvent", p1}}

	srv := newE2EServer(t, client)
	defer srv.Close()

	reqBody := `{
		"model":"claude-sonnet-4-6",
		"messages":[
			{"role":"user","content":"msg1"},
			{"role":"user","content":"msg2"},
			{"role":"assistant","content":"reply"},
			{"role":"user","content":"msg3"}
		],
		"stream":false
	}`
	resp := postMessages(t, srv.URL, reqBody)
	defer func() { _ = resp.Body.Close() }()

	requireCaptured(t, client)

	history := client.captured.ConversationState.History
	if len(history) != 2 {
		t.Fatalf("history len = %d, want 2", len(history))
	}
	first := history[0].UserInputMessage
	if first == nil {
		t.Fatal("first entry not user")
	}
	if !strings.Contains(first.Content, "msg1") || !strings.Contains(first.Content, "msg2") {
		t.Fatalf("merged content = %q", first.Content)
	}
}

func TestE2E_ToolReferenceBlockSkipped(t *testing.T) {
	p1 := mustJSON(map[string]string{"content": "ok"})
	client := &capturingClient{events: []any{"assistantResponseEvent", p1}}

	srv := newE2EServer(t, client)
	defer srv.Close()

	reqBody := `{
		"model":"claude-sonnet-4-6",
		"messages":[{"role":"user","content":[
			{"type":"tool_reference","tool_name":"Bash"},
			{"type":"text","text":"use this tool"}
		]}],
		"stream":false
	}`
	resp := postMessages(t, srv.URL, reqBody)
	defer func() { _ = resp.Body.Close() }()

	requireStatus(t, resp, 200)
	requireCaptured(t, client)

	content := client.captured.ConversationState.CurrentMessage.UserInputMessage.Content
	if strings.Contains(content, "tool_reference") {
		t.Fatalf("tool_reference should be skipped, got: %q", content)
	}
	if !strings.Contains(content, "use this tool") {
		t.Fatalf("text content missing: %q", content)
	}
}

func TestE2E_UnknownContentBlock(t *testing.T) {
	p1 := mustJSON(map[string]string{"content": "ok"})
	client := &capturingClient{events: []any{"assistantResponseEvent", p1}}

	srv := newE2EServer(t, client)
	defer srv.Close()

	reqBody := `{
		"model":"claude-sonnet-4-6",
		"messages":[{"role":"user","content":[
			{"type":"future_block"},
			{"type":"text","text":"hello"}
		]}],
		"stream":false
	}`
	resp := postMessages(t, srv.URL, reqBody)
	defer func() { _ = resp.Body.Close() }()

	requireStatus(t, resp, 200)
	requireCaptured(t, client)

	content := client.captured.ConversationState.CurrentMessage.UserInputMessage.Content
	if !strings.Contains(content, "[future_block]") {
		t.Fatalf("unknown block not converted: %q", content)
	}
}

func TestE2E_KiroConstraints(t *testing.T) {
	p1 := mustJSON(map[string]string{"content": "ok"})
	client := &capturingClient{events: []any{"assistantResponseEvent", p1}}

	srv := newE2EServer(t, client)
	defer srv.Close()

	reqBody := `{
		"model":"claude-sonnet-4-6",
		"messages":[
			{"role":"assistant","content":"I start"},
			{"role":"user","content":"hello"}
		],
		"stream":false
	}`
	resp := postMessages(t, srv.URL, reqBody)
	defer func() { _ = resp.Body.Close() }()

	requireStatus(t, resp, 200)
	requireCaptured(t, client)

	history := client.captured.ConversationState.History
	if len(history) > 0 && history[0].UserInputMessage == nil {
		t.Fatal("first history entry should be user")
	}
}
