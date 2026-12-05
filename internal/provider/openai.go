package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

type wireCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type requestCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type openAIMessage struct {
	Role       string        `json:"role"`
	Content    *string       `json:"content"`
	ToolCalls  []requestCall `json:"tool_calls,omitempty"`
	ToolCallID string        `json:"tool_call_id,omitempty"`
}

type openAITool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

func openAIMessages(system string, messages []Message) []openAIMessage {
	var out []openAIMessage
	if system != "" {
		out = append(out, openAIMessage{Role: "system", Content: &system})
	}
	for _, m := range messages {
		for _, r := range m.ToolResults {
			out = append(out, openAIMessage{Role: "tool", ToolCallID: r.ToolUseID, Content: &r.Content})
		}
		if len(m.ToolResults) > 0 && m.Content == "" {
			continue
		}
		wire := openAIMessage{Role: m.Role}
		if m.Content != "" || len(m.ToolUses) == 0 {
			wire.Content = &m.Content
		}
		for _, u := range m.ToolUses {
			call := requestCall{ID: u.ID, Type: "function"}
			call.Function.Name = u.Name
			call.Function.Arguments = string(u.Input)
			if call.Function.Arguments == "" {
				call.Function.Arguments = "{}"
			}
			wire.ToolCalls = append(wire.ToolCalls, call)
		}
		out = append(out, wire)
	}
	return out
}

type chunk struct {
	Choices []struct {
		Delta struct {
			Content   string     `json:"content"`
			ToolCalls []wireCall `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int64 `json:"prompt_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
	} `json:"usage"`
}

// StopReason is end_turn, tool_use or max_tokens for the finish reasons that map; any other finish reason is passed through unchanged.
// It gives up when the provider sends no line for idleTimeout, the wait for the response headers included.
func StreamOpenAI(ctx context.Context, baseURL, apiKey string, req Request, idleTimeout time.Duration, onText func(string) error) (Result, error) {
	var tools []openAITool
	for _, t := range req.Tools {
		var wire openAITool
		wire.Type = "function"
		wire.Function.Name, wire.Function.Description, wire.Function.Parameters = t.Name, t.Description, t.InputSchema
		tools = append(tools, wire)
	}
	body, err := json.Marshal(struct {
		Model         string          `json:"model"`
		Messages      []openAIMessage `json:"messages"`
		Tools         []openAITool    `json:"tools,omitempty"`
		MaxTokens     int             `json:"max_tokens"`
		Stream        bool            `json:"stream"`
		StreamOptions map[string]bool `json:"stream_options"`
	}{req.Model, openAIMessages(req.System, req.Messages), tools, req.MaxTokens, true, map[string]bool{"include_usage": true}})
	if err != nil {
		return Result{}, err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	idle := time.AfterFunc(idleTimeout, func() { cancel(fmt.Errorf("no data for %s", idleTimeout)) })
	defer idle.Stop()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return Result{}, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(httpReq)
	if err != nil {
		return Result{}, fmt.Errorf("provider: %w", causeOr(ctx, err))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		var failure struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&failure); err != nil {
			return Result{}, fmt.Errorf("provider: status %d: %w", resp.StatusCode, err)
		}
		return Result{}, fmt.Errorf("provider: status %d: %s: %s", resp.StatusCode, failure.Error.Code, failure.Error.Message)
	}

	var result Result
	var calls []wireCall
	lines := bufio.NewReader(resp.Body)
	for {
		line, err := lines.ReadString('\n')
		if err != nil {
			return result, fmt.Errorf("provider: stream ended before [DONE]: %w", causeOr(ctx, err))
		}
		idle.Reset(idleTimeout)
		data, isData := strings.CutPrefix(line, "data:")
		if !isData {
			continue
		}
		if strings.TrimSpace(data) == "[DONE]" {
			for _, c := range calls {
				if !json.Valid([]byte(c.Function.Arguments)) {
					return result, fmt.Errorf("provider: tool call %s has arguments that are not JSON", c.Function.Name)
				}
				result.ToolUses = append(result.ToolUses, ToolUse{ID: c.ID, Name: c.Function.Name, Input: json.RawMessage(c.Function.Arguments)})
			}
			return result, nil
		}
		var c chunk
		if err := json.Unmarshal([]byte(data), &c); err != nil {
			return result, fmt.Errorf("provider: stream chunk: %w", err)
		}
		if c.Usage != nil {
			result.Usage = Usage{InputTokens: c.Usage.PromptTokens, OutputTokens: c.Usage.CompletionTokens}
		}
		for _, choice := range c.Choices {
			switch choice.FinishReason {
			case "":
			case "stop":
				result.StopReason = "end_turn"
			case "length":
				result.StopReason = "max_tokens"
			case "tool_calls":
				result.StopReason = "tool_use"
			default:
				result.StopReason = choice.FinishReason
			}
			for _, d := range choice.Delta.ToolCalls {
				if d.Index < 0 || d.Index > 63 {
					return result, fmt.Errorf("provider: tool call index %d out of range", d.Index)
				}
				for len(calls) <= d.Index {
					calls = append(calls, wireCall{})
				}
				c := &calls[d.Index]
				if d.ID != "" {
					c.ID = d.ID
				}
				if d.Function.Name != "" {
					c.Function.Name = d.Function.Name
				}
				c.Function.Arguments += d.Function.Arguments
			}
			if choice.Delta.Content == "" {
				continue
			}
			if err := onText(choice.Delta.Content); err != nil {
				return result, err
			}
		}
	}
}
