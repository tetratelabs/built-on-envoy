// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package impl

import (
	"encoding/json"
	"fmt"
	"strings"
)

// contentPart represents a single part in a multimodal content array.
type contentPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// ParseChatRequest parses an OpenAI chat completions request body and extracts
// user prompts and system/document messages for use with Prompt Shield.
func ParseChatRequest(body []byte) (userParts []string, err error) {
	var req CreateChatCompletionRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}

	for _, msg := range req.Messages {
		if msg.Role == "user" {
			text := extractContent(msg.Content)
			userParts = append(userParts, text)
		}
	}

	return userParts, nil
}

// ReplaceUserPrompts replaces the text of the user messages in the chat completions request
// represented in the provided requestBytes with the provided list of messages. Everything else in
// the request is kept as received, including the fields CreateChatCompletionRequest does not model.
func ReplaceUserPrompts(requestBytes []byte, messages []string) ([]byte, error) {
	var req struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(requestBytes, &req); err != nil {
		return nil, err
	}
	reqMessages := req.Messages

	userMessageIndex := 0
	for i, raw := range reqMessages {
		var msg ChatCompletionRequestMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			return nil, fmt.Errorf("unmarshal message: %w", err)
		}
		// We're only dealing with user messages
		if msg.Role != "user" {
			continue
		}
		if userMessageIndex == len(messages) {
			return nil, fmt.Errorf("there are more user messages in the request than replacements")
		}
		text := messages[userMessageIndex] //nolint:gosec
		userMessageIndex++
		if text == extractContent(msg.Content) {
			// The guardrails did not change this message, so keep it as received.
			continue
		}

		var (
			content json.RawMessage
			err     error
		)
		switch {
		case isString(msg.Content):
			content, err = json.Marshal(text)
		case isText(msg.Content):
			content, err = replaceTextParts(msg.Content, text)
		default:
			// ParseChatRequest found no text in this message, so there is nothing to replace.
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("replace content: %w", err)
		}
		if reqMessages[i], err = setField(raw, "content", content); err != nil {
			return nil, fmt.Errorf("replace message: %w", err)
		}
	}

	if userMessageIndex != len(messages) {
		return nil, fmt.Errorf("guardrail returned %d outputs for %d user messages", len(messages), userMessageIndex)
	}

	b, err := json.Marshal(reqMessages)
	if err != nil {
		return nil, fmt.Errorf("marshal messages: %w", err)
	}

	b, err = setField(requestBytes, "messages", b)
	if err != nil {
		return nil, fmt.Errorf("marshal req with replaced texts: %w", err)
	}

	return b, nil
}

// replaceTextParts replaces the text of a content array and keeps its other parts, such as images.
// ParseChatRequest joins all the text parts into a single prompt, so the replacement goes in the
// first text part and the remaining text parts are removed.
func replaceTextParts(content json.RawMessage, text string) (json.RawMessage, error) {
	var parts []json.RawMessage
	if err := json.Unmarshal(content, &parts); err != nil {
		return nil, err
	}
	newText, err := json.Marshal(text)
	if err != nil {
		return nil, err
	}

	replaced := false
	newParts := make([]json.RawMessage, 0, len(parts))
	for _, raw := range parts {
		var part contentPart
		if err = json.Unmarshal(raw, &part); err != nil {
			return nil, err
		}
		if part.Type == "text" {
			if replaced {
				continue
			}
			if raw, err = setField(raw, "text", newText); err != nil {
				return nil, err
			}
			replaced = true
		}
		newParts = append(newParts, raw)
	}
	return json.Marshal(newParts)
}

// setField sets a field of a JSON object and keeps the other ones as they are.
func setField(object json.RawMessage, name string, value json.RawMessage) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(object, &fields); err != nil {
		return nil, err
	}
	// encoding/json ignores the case of the field names, so the text may have been read from "Content".
	// Remove that field too, or the original text would stay in the request.
	for k := range fields {
		if strings.EqualFold(k, name) {
			delete(fields, k)
		}
	}
	fields[name] = value
	return json.Marshal(fields)
}

// isText returns true if the privded Content is of type "text" or false otherwise
func isText(content json.RawMessage) bool {
	if len(content) == 0 {
		return false
	}

	var parts []contentPart
	if err := json.Unmarshal(content, &parts); err == nil {
		return true
	}

	return false
}

// isString returns true if the privded Content is of type "text" or false otherwise
func isString(content json.RawMessage) bool {
	if len(content) == 0 {
		return false
	}

	var s string
	if err := json.Unmarshal(content, &s); err == nil {
		return true
	}

	return false
}

// extractContent handles both string and array content formats.
func extractContent(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}

	// Try string first.
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}

	// Try array of content parts.
	var parts []contentPart
	if err := json.Unmarshal(raw, &parts); err == nil {
		var texts []string
		for _, p := range parts {
			if p.Type == "text" && p.Text != "" {
				texts = append(texts, p.Text)
			}
		}
		return joinStrings(texts, "\n")
	}

	return ""
}

func joinStrings(parts []string, sep string) string {
	return strings.Join(parts, sep)
}
