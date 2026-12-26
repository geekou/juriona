package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

var chatHTTPTransport = externalHTTPClient(10 * time.Minute).Transport

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

func (a *API) requestChat(ctx context.Context, base, key, model, thinking string, history []chatMessage, stream bool, files []aiAttachment, webSearch bool) (*http.Response, error) {
	messages := make([]any, 0, len(history))
	for i, entry := range history {
		if len(files) == 0 || i != len(history)-1 {
			messages = append(messages, entry)
			continue
		}
		content := []map[string]string{{"type": "text", "text": entry.Content}}
		for _, file := range files {
			content = append(content, map[string]string{"type": "file", "file_id": file.fileID})
		}
		messages = append(messages, map[string]any{"role": "user", "content": content})
	}
	body := map[string]any{"model": model, "messages": messages, "stream": stream, "thinking": map[string]string{"type": "disabled"}}
	if webSearch {
		body["tools"] = []map[string]string{{"type": "deepseek_web_search", "name": "deepseek_web_search"}}
	}
	if thinking != "none" && thinking != "" {
		body["thinking"] = map[string]string{"type": "enabled"}
		body["reasoning_effort"] = thinking
	}
	body["safety_check"] = map[string]string{"level": "high"}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/chat/completions", bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	return a.chatProviderClient(10 * time.Minute).Do(req)
}

type chatFrame struct {
	Error   json.RawMessage `json:"error"`
	Choices []struct {
		Message   chatProviderMessage `json:"message"`
		Delta     chatProviderMessage `json:"delta"`
		Finish    string              `json:"finish_reason"`
		ToolEvent struct {
			Type string `json:"type"`
			Call struct {
				Type string `json:"type"`
			} `json:"call"`
		} `json:"server_tool_event"`
	} `json:"choices"`
	Usage json.RawMessage `json:"usage"`
}

type chatProviderMessage struct {
	Content     string           `json:"content"`
	Reasoning   string           `json:"reasoning_content"`
	Annotations []chatAnnotation `json:"annotations"`
}

var errChatRefused = errors.New("chat declined by provider")
var errChatReply = errors.New("incomplete or invalid chat reply")

func checkedReply(answer, finish string) (string, string, error) {
	if finish == "content_filter" || finish == "refusal" {
		return "", "", errChatRefused
	}
	if strings.TrimSpace(answer) == "" || len(answer) > 1<<20 || strings.ContainsRune(answer, 0) || (finish != "stop" && finish != "length") {
		return "", "", errChatReply
	}
	return answer, finish, nil
}

func readChatReply(r io.Reader) (string, string, error) {
	return readChatReplyWithCitations(r, nil)
}

func readChatReplyWithCitations(r io.Reader, annotations *[]chatAnnotation) (string, string, error) {
	var frame chatFrame
	data, err := io.ReadAll(io.LimitReader(r, (8<<20)+1))
	if err != nil || len(data) > 8<<20 || json.Unmarshal(data, &frame) != nil || len(frame.Error) != 0 || len(frame.Choices) != 1 {
		return "", "", errChatReply
	}
	c := frame.Choices[0]
	if annotations != nil {
		*annotations = c.Message.Annotations
	}
	return checkedReply(c.Message.Content, c.Finish)
}

// SSE frames end at an empty line. Ignore keep-alive comments and reasoning.
// A broken stream must never become a completed turn in the next context.
func readChatStream(r io.Reader, delta func(string) error) (string, string, error) {
	return readChatStreamProgress(r, delta, nil, nil, nil)
}

func readChatStreamProgress(r io.Reader, delta func(string) error, thinkingStarted func() error, searchStarted func() error, annotations *[]chatAnnotation) (string, string, error) {
	scanner := bufio.NewScanner(io.LimitReader(r, 32<<20))
	scanner.Buffer(make([]byte, 4096), 2<<20)
	var data, answer strings.Builder
	var finish string
	for scanner.Scan() {
		line := scanner.Text()
		if line != "" {
			if value, ok := strings.CutPrefix(line, "data:"); ok {
				data.WriteString(strings.TrimPrefix(value, " "))
				data.WriteByte('\n')
				if data.Len() > 2<<20 {
					return "", "", errChatReply
				}
			}
			continue
		}
		if data.Len() == 0 {
			continue
		}
		payload := strings.TrimSpace(data.String())
		data.Reset()
		if payload == "[DONE]" {
			return checkedReply(answer.String(), finish)
		}
		var frame chatFrame
		if json.Unmarshal([]byte(payload), &frame) != nil || len(frame.Error) != 0 {
			return "", "", errChatReply
		}
		if len(frame.Choices) == 0 && len(frame.Usage) > 0 {
			continue
		}
		if len(frame.Choices) != 1 || finish != "" {
			return "", "", errChatReply
		}
		c := frame.Choices[0]
		finish = c.Finish
		if searchStarted != nil && c.ToolEvent.Type == "call_started" && c.ToolEvent.Call.Type == "deepseek_web_search" {
			if err := searchStarted(); err != nil {
				return "", "", err
			}
			searchStarted = nil
		}
		if annotations != nil && finish != "" {
			*annotations = c.Delta.Annotations
		}
		if finish == "content_filter" || finish == "refusal" {
			return "", "", errChatRefused
		}
		if c.Delta.Reasoning != "" && thinkingStarted != nil {
			if err := thinkingStarted(); err != nil {
				return "", "", err
			}
			thinkingStarted = nil
		}
		if text := c.Delta.Content; text != "" {
			if answer.Len()+len(text) > 1<<20 || strings.ContainsRune(text, 0) {
				return "", "", errChatReply
			}
			if err := delta(text); err != nil {
				return "", "", err
			}
			answer.WriteString(text)
		}
	}
	return "", "", errChatReply
}
