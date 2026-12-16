package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
)

var thinkingKeys = []string{
	"reasoning_content",
	"reasoning",
	"reasoning_details",
	"thinking",
	"thought",
	"thought_signature",
	"thinking_blocks",
	"signature",
}

var thinkingBlockTypes = map[string]bool{
	"thinking":          true,
	"redacted_thinking": true,
	"thought":           true,
	"reasoning":         true,
}

func stripLeadingTags(text string, tags []string) string {
	if text == "" || len(tags) == 0 {
		return text
	}
	out := strings.TrimLeft(text, " \t\r\n")
	for _, tag := range tags {
		re := regexp.MustCompile(`(?i)^` + regexp.QuoteMeta(tag) + `(?:\s+|$)`)
		out = re.ReplaceAllString(out, "")
	}
	if strings.TrimSpace(out) == "" {
		return text
	}
	return out
}

func stripTagsInMessage(msg map[string]any, tags []string) {
	if msg == nil || len(tags) == 0 {
		return
	}
	if s, ok := msg["content"].(string); ok {
		msg["content"] = stripLeadingTags(s, tags)
		return
	}
	if arr, ok := msg["content"].([]any); ok {
		for _, item := range arr {
			part, ok := item.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := part["type"].(string)
			if typ == "text" || typ == "input_text" || typ == "" {
				if txt, ok := part["text"].(string); ok && txt != "" {
					part["text"] = stripLeadingTags(txt, tags)
					return
				}
			}
		}
	}
	if parts, ok := msg["parts"].([]any); ok {
		for _, item := range parts {
			part, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if txt, ok := part["text"].(string); ok && txt != "" {
				part["text"] = stripLeadingTags(txt, tags)
				return
			}
		}
	}
}

func sanitizeAssistantContentBlocks(arr []any) []any {
	out := make([]any, 0, len(arr))
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if ok {
			if typ, _ := m["type"].(string); thinkingBlockTypes[typ] {
				continue
			}
			if th, ok := m["thought"].(bool); ok && th {
				continue
			}
			delete(m, "thoughtSignature")
			delete(m, "thought_signature")
			delete(m, "signature")
		}
		out = append(out, item)
	}
	return out
}

func prepareTargetRequestBody(protocol string, rawBody []byte, targetModel string, stripThinking bool, matchedTags []string) []byte {
	if len(bytes.TrimSpace(rawBody)) == 0 {
		return bytes.Clone(rawBody)
	}
	var body map[string]any
	if err := json.Unmarshal(rawBody, &body); err != nil || body == nil {
		return bytes.Clone(rawBody)
	}

	if _, hasModel := body["model"]; hasModel && targetModel != "" {
		body["model"] = targetModel
	}

	if protocol == "openai-response" {
		if inp, ok := body["input"].(string); ok && len(matchedTags) > 0 {
			body["input"] = stripLeadingTags(inp, matchedTags)
		} else if items, ok := body["input"].([]any); ok {
			lastUserIdx := -1
			if len(matchedTags) > 0 {
				for i := len(items) - 1; i >= 0; i-- {
					if m, ok := items[i].(map[string]any); ok {
						if role, _ := m["role"].(string); role == "user" {
							lastUserIdx = i
							break
						}
					}
				}
			}
			out := make([]any, 0, len(items))
			for i, item := range items {
				m, ok := item.(map[string]any)
				if !ok {
					out = append(out, item)
					continue
				}
				if stripThinking {
					if typ, _ := m["type"].(string); thinkingBlockTypes[typ] {
						continue
					}
					if role, _ := m["role"].(string); role == "assistant" {
						for _, k := range thinkingKeys {
							delete(m, k)
						}
						if arr, ok := m["content"].([]any); ok {
							m["content"] = sanitizeAssistantContentBlocks(arr)
						}
					}
				}
				if i == lastUserIdx {
					stripTagsInMessage(m, matchedTags)
				}
				out = append(out, m)
			}
			body["input"] = out
		}
	} else if protocol == "gemini" {
		if contents, ok := body["contents"].([]any); ok {
			lastUserIdx := -1
			if len(matchedTags) > 0 {
				for i := len(contents) - 1; i >= 0; i-- {
					if m, ok := contents[i].(map[string]any); ok {
						if role, _ := m["role"].(string); role == "user" || role == "" {
							lastUserIdx = i
							break
						}
					}
				}
			}
			for i, item := range contents {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if i == lastUserIdx {
					stripTagsInMessage(m, matchedTags)
				}
				if stripThinking {
					if role, _ := m["role"].(string); role == "model" {
						if parts, ok := m["parts"].([]any); ok {
							m["parts"] = sanitizeAssistantContentBlocks(parts)
						}
					}
				}
			}
		}
	} else {
		if msgs, ok := body["messages"].([]any); ok {
			lastUserIdx := -1
			if len(matchedTags) > 0 {
				for i := len(msgs) - 1; i >= 0; i-- {
					if m, ok := msgs[i].(map[string]any); ok {
						if role, _ := m["role"].(string); role == "user" {
							lastUserIdx = i
							break
						}
					}
				}
			}
			for i, item := range msgs {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if i == lastUserIdx {
					stripTagsInMessage(m, matchedTags)
				}
				if stripThinking {
					if role, _ := m["role"].(string); role == "assistant" {
						for _, k := range thinkingKeys {
							delete(m, k)
						}
						if arr, ok := m["content"].([]any); ok {
							filtered := sanitizeAssistantContentBlocks(arr)
							if len(filtered) > 0 {
								m["content"] = filtered
							} else if m["tool_calls"] != nil {
								m["content"] = nil
							} else {
								m["content"] = ""
							}
						}
					}
				}
			}
		}
	}

	encoded, err := json.Marshal(body)
	if err != nil {
		return bytes.Clone(rawBody)
	}
	return encoded
}

func inferProtocol(rawBody []byte) string {
	var body map[string]any
	if err := json.Unmarshal(rawBody, &body); err != nil || body == nil {
		return ""
	}
	if _, ok := body["input"]; ok {
		return "openai-response"
	}
	if _, ok := body["instructions"]; ok {
		return "openai-response"
	}
	if _, ok := body["system"]; ok {
		return "claude"
	}
	if _, ok := body["messages"]; ok {
		return "openai"
	}
	if _, ok := body["contents"]; ok {
		return "gemini"
	}
	return ""
}

func normalizeProtocol(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "anthropic":
		return "claude"
	case "responses", "openai-responses", "openai_responses":
		return "openai-response"
	case "chat-completions", "chat_completions", "openai-chat-completions", "openai_chat_completions":
		return "openai"
	case "gemini-cli":
		return "interactions"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

func sanitizeNestedHeaders(headers http.Header) http.Header {
	if headers == nil {
		return nil
	}
	out := make(http.Header)
	for key, values := range headers {
		lower := strings.ToLower(strings.TrimSpace(key))
		if lower == "" {
			continue
		}
		if lower == "authorization" || lower == "proxy-authorization" || lower == "cookie" ||
			lower == "set-cookie" || lower == "x-api-key" || lower == "api-key" || lower == "apikey" ||
			lower == "x-goog-api-key" || lower == "host" || lower == "content-length" ||
			strings.Contains(lower, "api-key") || strings.Contains(lower, "token") ||
			strings.Contains(lower, "secret") || strings.Contains(lower, "credential") {
			continue
		}
		out[key] = append([]string(nil), values...)
	}
	return out
}

func cloneHeader(h http.Header) http.Header {
	if h == nil {
		return nil
	}
	out := make(http.Header, len(h))
	for k, v := range h {
		out[k] = append([]string(nil), v...)
	}
	return out
}
