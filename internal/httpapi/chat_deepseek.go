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

func (a *API) requestChat(ctx context.Context, base, key, model, thinking string, history []chatMessage, stream bool) (*http.Response, error) {
	body := map[string]any{"model": model, "messages": history, "stream": stream, "thinking": map[string]string{"type": "disabled"}}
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
	client := &http.Client{Timeout: 10 * time.Minute, Transport: chatHTTPTransport}
	if a.chatTransport != nil {
		client.Transport = a.chatTransport
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client.Do(req)
}

type chatFrame struct {
	Error   json.RawMessage `json:"error"`
	Choices []struct {
		Message chatMessage `json:"message"`
		Delta   chatMessage `json:"delta"`
		Finish  string      `json:"finish_reason"`
	} `json:"choices"`
	Usage json.RawMessage `json:"usage"`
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
	var frame chatFrame
	data, err := io.ReadAll(io.LimitReader(r, (8<<20)+1))
	if err != nil || len(data) > 8<<20 || json.Unmarshal(data, &frame) != nil || len(frame.Error) != 0 || len(frame.Choices) != 1 {
		return "", "", errChatReply
	}
	c := frame.Choices[0]
	return checkedReply(c.Message.Content, c.Finish)
}

// SSE frames end at an empty line. Ignore keep-alive comments and reasoning.
// A broken stream must never become a completed turn in the next context.
func readChatStream(r io.Reader, delta func(string) error) (string, string, error) {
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
		if finish == "content_filter" || finish == "refusal" {
			return "", "", errChatRefused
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
