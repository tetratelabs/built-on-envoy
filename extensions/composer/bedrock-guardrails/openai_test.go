// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package impl

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// Tests for ParseChatRequest

func TestParseChatRequest_SimpleUserMessage(t *testing.T) {
	body := []byte(`{
		"messages": [
			{"role": "user", "content": "Hello, world!"}
		]
	}`)

	userPrompt, err := ParseChatRequest(body)
	require.NoError(t, err)
	require.Equal(t, []string{"Hello, world!"}, userPrompt)
}

func TestParseChatRequest_MultipleUserMessages(t *testing.T) {
	body := []byte(`{
		"messages": [
			{"role": "user", "content": "First message"},
			{"role": "user", "content": "Second message"}
		]
	}`)

	userPrompt, err := ParseChatRequest(body)
	require.NoError(t, err)
	require.Equal(t, []string{"First message", "Second message"}, userPrompt)
}

func TestParseChatRequest_ArrayContent(t *testing.T) {
	body := []byte(`{
		"messages": [
			{
				"role": "user",
				"content": [
					{"type": "text", "text": "First part"},
					{"type": "text", "text": "Second part"}
				]
			}
		]
	}`)

	userPrompt, err := ParseChatRequest(body)
	require.NoError(t, err)
	require.Equal(t, []string{"First part\nSecond part"}, userPrompt)
}

func TestParseChatRequest_ArrayContentWithNonText(t *testing.T) {
	body := []byte(`{
		"messages": [
			{
				"role": "user",
				"content": [
					{"type": "text", "text": "Text part"},
					{"type": "image_url", "image_url": {"url": "https://example.com/image.jpg"}}
				]
			}
		]
	}`)

	userPrompt, err := ParseChatRequest(body)
	require.NoError(t, err)
	require.Equal(t, []string{"Text part"}, userPrompt)
}

func TestParseChatRequest_MixedRoles(t *testing.T) {
	body := []byte(`{
		"messages": [
			{"role": "system", "content": "System prompt"},
			{"role": "user", "content": "First question"},
			{"role": "assistant", "content": "First answer"},
			{"role": "user", "content": "Second question"}
		]
	}`)

	userPrompt, err := ParseChatRequest(body)
	require.NoError(t, err)
	require.Equal(t, []string{"First question", "Second question"}, userPrompt)
}

func TestParseChatRequest_EmptyContent(t *testing.T) {
	body := []byte(`{
		"messages": [
			{"role": "user", "content": ""}
		]
	}`)

	userPrompt, err := ParseChatRequest(body)
	require.NoError(t, err)
	require.Equal(t, []string{""}, userPrompt)
}

func TestParseChatRequest_NoMessages(t *testing.T) {
	body := []byte(`{"messages": []}`)

	userPrompt, err := ParseChatRequest(body)
	require.NoError(t, err)
	require.Empty(t, userPrompt)
}

func TestParseChatRequest_InvalidJSON(t *testing.T) {
	body := []byte(`{invalid json}`)

	userPrompt, err := ParseChatRequest(body)
	require.Error(t, err)
	require.Empty(t, userPrompt)
}

func TestParseChatRequest_EmptyBody(t *testing.T) {
	body := []byte(``)

	userPrompt, err := ParseChatRequest(body)
	require.Error(t, err)
	require.Empty(t, userPrompt)
}

func TestParseChatRequest_EmptyArrayContent(t *testing.T) {
	body := []byte(`{
		"messages": [
			{"role": "user", "content": []}
		]
	}`)

	userPrompt, err := ParseChatRequest(body)
	require.NoError(t, err)
	require.Equal(t, []string{""}, userPrompt)
}

func TestParseChatRequest_ArrayContentEmptyText(t *testing.T) {
	body := []byte(`{
		"messages": [
			{
				"role": "user",
				"content": [
					{"type": "text", "text": ""}
				]
			}
		]
	}`)

	userPrompt, err := ParseChatRequest(body)
	require.NoError(t, err)
	require.Equal(t, []string{""}, userPrompt)
}

// Tests for extractContent

func TestExtractContent_EmptyRawMessage(t *testing.T) {
	result := extractContent(nil)
	require.Empty(t, result)
}

func TestExtractContent_StringContent(t *testing.T) {
	raw := []byte(`"Simple string content"`)
	result := extractContent(raw)
	require.Equal(t, "Simple string content", result)
}

func TestExtractContent_ArrayContent(t *testing.T) {
	raw := []byte(`[
		{"type": "text", "text": "Part 1"},
		{"type": "text", "text": "Part 2"}
	]`)
	result := extractContent(raw)
	require.Equal(t, "Part 1\nPart 2", result)
}

func TestExtractContent_InvalidJSON(t *testing.T) {
	raw := []byte(`{invalid}`)
	result := extractContent(raw)
	require.Empty(t, result)
}

// Tests for joinStrings

func TestJoinStrings_MultipleParts(t *testing.T) {
	parts := []string{"a", "b", "c"}
	result := joinStrings(parts, ",")
	require.Equal(t, "a,b,c", result)
}

func TestJoinStrings_EmptySlice(t *testing.T) {
	parts := []string{}
	result := joinStrings(parts, ",")
	require.Empty(t, result)
}

func TestJoinStrings_SinglePart(t *testing.T) {
	parts := []string{"only"}
	result := joinStrings(parts, ",")
	require.Equal(t, "only", result)
}

func TestJoinStrings_EmptyStrings(t *testing.T) {
	parts := []string{"", "", ""}
	result := joinStrings(parts, ",")
	require.Equal(t, ",,", result)
}

// Tests for ReplaceUserPrompts

func TestReplaceUserPrompts_ArrayContent_SingleUserMessage(t *testing.T) {
	body := []byte(`{
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "Original text"}]}
		],
		"model": "gpt-4o"
	}`)

	result, err := ReplaceUserPrompts(body, []string{"Replacement text"})
	require.NoError(t, err)

	var req CreateChatCompletionRequest
	require.NoError(t, json.Unmarshal(result, &req))
	require.Len(t, req.Messages, 1)
	require.Equal(t, "user", req.Messages[0].Role)

	require.JSONEq(t, `[{"type": "text", "text": "Replacement text"}]`, string(req.Messages[0].Content))
}

func TestReplaceUserPrompts_ArrayContent_MultipleUserMessages(t *testing.T) {
	body := []byte(`{
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "First original"}]},
			{"role": "user", "content": [{"type": "text", "text": "Second original"}]}
		],
		"model": "gpt-4o"
	}`)

	result, err := ReplaceUserPrompts(body, []string{"First replacement", "Second replacement"})
	require.NoError(t, err)

	var req CreateChatCompletionRequest
	require.NoError(t, json.Unmarshal(result, &req))
	require.Len(t, req.Messages, 2)

	require.JSONEq(t, `[{"type": "text", "text": "First replacement"}]`, string(req.Messages[0].Content))
	require.JSONEq(t, `[{"type": "text", "text": "Second replacement"}]`, string(req.Messages[1].Content))
}

func TestReplaceUserPrompts_PreservesNonUserMessages(t *testing.T) {
	body := []byte(`{
		"messages": [
			{"role": "system", "content": "You are a helpful assistant."},
			{"role": "user", "content": [{"type": "text", "text": "Original"}]},
			{"role": "assistant", "content": null, "refusal": null, "tool_calls": [
				{"id": "call_1", "type": "function", "function": {"name": "lookup", "arguments": "{}"}}
			]},
			{"role": "tool", "tool_call_id": "call_1", "content": "42"},
			{"role": "user", "name": "bob", "content": "Follow-up"}
		],
		"model": "gpt-4o"
	}`)

	result, err := ReplaceUserPrompts(body, []string{"Replacement 1", "Replacement 2"})
	require.NoError(t, err)
	require.JSONEq(t, `{
		"messages": [
			{"role": "system", "content": "You are a helpful assistant."},
			{"role": "user", "content": [{"type": "text", "text": "Replacement 1"}]},
			{"role": "assistant", "content": null, "refusal": null, "tool_calls": [
				{"id": "call_1", "type": "function", "function": {"name": "lookup", "arguments": "{}"}}
			]},
			{"role": "tool", "tool_call_id": "call_1", "content": "42"},
			{"role": "user", "name": "bob", "content": "Replacement 2"}
		],
		"model": "gpt-4o"
	}`, string(result))
}

func TestReplaceUserPrompts_NonUserMessageAfterLastUserMessage(t *testing.T) {
	body := []byte(`{
		"messages": [
			{"role": "user", "content": "Original"},
			{"role": "assistant", "content": "Sure!"}
		],
		"model": "gpt-4o"
	}`)

	result, err := ReplaceUserPrompts(body, []string{"Replacement"})
	require.NoError(t, err)
	require.JSONEq(t, `{
		"messages": [
			{"role": "user", "content": "Replacement"},
			{"role": "assistant", "content": "Sure!"}
		],
		"model": "gpt-4o"
	}`, string(result))
}

func TestReplaceUserPrompts_ArrayContent_PreservesNonTextParts(t *testing.T) {
	body := []byte(`{
		"messages": [
			{"role": "user", "content": [
				{"type": "text", "text": "First part"},
				{"type": "image_url", "image_url": {"url": "https://example.com/image.jpg"}},
				{"type": "text", "text": "Second part"}
			]},
			{"role": "user", "content": [
				{"type": "image_url", "image_url": {"url": "https://example.com/other.jpg"}}
			]}
		],
		"model": "gpt-4o"
	}`)

	// The text parts of a message are sent to the guardrail as a single text.
	result, err := ReplaceUserPrompts(body, []string{"First part\nMasked part", ""})
	require.NoError(t, err)
	require.JSONEq(t, `{
		"messages": [
			{"role": "user", "content": [
				{"type": "text", "text": "First part\nMasked part"},
				{"type": "image_url", "image_url": {"url": "https://example.com/image.jpg"}}
			]},
			{"role": "user", "content": [
				{"type": "image_url", "image_url": {"url": "https://example.com/other.jpg"}}
			]}
		],
		"model": "gpt-4o"
	}`, string(result))
}

func TestReplaceUserPrompts_KeepsUnchangedMessages(t *testing.T) {
	body := []byte(`{
		"messages": [
			{"role": "user", "content": [
				{"type": "text", "text": "Image A:"},
				{"type": "image_url", "image_url": {"url": "https://example.com/a.jpg"}},
				{"type": "text", "text": "Image B:", "cache_control": {"type": "ephemeral"}},
				{"type": "image_url", "image_url": {"url": "https://example.com/b.jpg"}}
			]},
			{"role": "user", "content": "My email is user@example.com"}
		],
		"model": "gpt-4o"
	}`)

	result, err := ReplaceUserPrompts(body, []string{"Image A:\nImage B:", "My email is {EMAIL}"})
	require.NoError(t, err)
	require.JSONEq(t, `{
		"messages": [
			{"role": "user", "content": [
				{"type": "text", "text": "Image A:"},
				{"type": "image_url", "image_url": {"url": "https://example.com/a.jpg"}},
				{"type": "text", "text": "Image B:", "cache_control": {"type": "ephemeral"}},
				{"type": "image_url", "image_url": {"url": "https://example.com/b.jpg"}}
			]},
			{"role": "user", "content": "My email is {EMAIL}"}
		],
		"model": "gpt-4o"
	}`, string(result))
}

func TestReplaceUserPrompts_ResultIsReadableByNextGuardrail(t *testing.T) {
	body := []byte(`{
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "Original"}]},
			{"role": "user", "content": "Follow-up"}
		],
		"model": "gpt-4o"
	}`)
	replacements := []string{"Replacement 1", "Replacement 2"}

	result, err := ReplaceUserPrompts(body, replacements)
	require.NoError(t, err)

	userPrompts, err := ParseChatRequest(result)
	require.NoError(t, err)
	require.Equal(t, replacements, userPrompts)
}

func TestReplaceUserPrompts_PreservesUnmodeledFields(t *testing.T) {
	body := []byte(`{
		"messages": [{"role": "user", "content": "Original"}],
		"model": "gpt-4o",
		"temperature": 0.2,
		"top_p": 0.9,
		"metadata": {"team": "a"}
	}`)

	result, err := ReplaceUserPrompts(body, []string{"Replacement"})
	require.NoError(t, err)
	require.JSONEq(t, `{
		"messages": [{"role": "user", "content": "Replacement"}],
		"model": "gpt-4o",
		"temperature": 0.2,
		"top_p": 0.9,
		"metadata": {"team": "a"}
	}`, string(result))
}

func TestReplaceUserPrompts_FieldNamesInOtherCase(t *testing.T) {
	// ParseChatRequest reads these fields too, so the original text must not stay in the request.
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "messages",
			body: `{"Messages": [{"role": "user", "content": "mail user@example.com"}], "model": "gpt-4o"}`,
			want: `{"messages": [{"role": "user", "content": "mail {EMAIL}"}], "model": "gpt-4o"}`,
		},
		{
			name: "content",
			body: `{"messages": [{"role": "user", "Content": "mail user@example.com"}], "model": "gpt-4o"}`,
			want: `{"messages": [{"role": "user", "content": "mail {EMAIL}"}], "model": "gpt-4o"}`,
		},
		{
			name: "text",
			body: `{"messages": [{"role": "user", "content": [{"type": "text", "Text": "mail user@example.com"}]}], "model": "gpt-4o"}`,
			want: `{"messages": [{"role": "user", "content": [{"type": "text", "text": "mail {EMAIL}"}]}], "model": "gpt-4o"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prompts, err := ParseChatRequest([]byte(tt.body))
			require.NoError(t, err)
			require.Equal(t, []string{"mail user@example.com"}, prompts)

			result, err := ReplaceUserPrompts([]byte(tt.body), []string{"mail {EMAIL}"})
			require.NoError(t, err)
			require.JSONEq(t, tt.want, string(result))
		})
	}
}

func TestReplaceUserPrompts_MessageWithoutContent(t *testing.T) {
	body := []byte(`{"messages": [{"role": "user"}, {"role": "user", "content": "Original"}], "model": "gpt-4o"}`)

	result, err := ReplaceUserPrompts(body, []string{"", "Replacement"})
	require.NoError(t, err)
	require.JSONEq(t,
		`{"messages": [{"role": "user"}, {"role": "user", "content": "Replacement"}], "model": "gpt-4o"}`,
		string(result))
}

func TestReplaceUserPrompts_FewerReplacementsThanUserMessages(t *testing.T) {
	body := []byte(`{
		"messages": [
			{"role": "user", "content": "First"},
			{"role": "user", "content": "Second"}
		],
		"model": "gpt-4o"
	}`)

	_, err := ReplaceUserPrompts(body, []string{"Replacement"})
	require.Error(t, err)
}

func TestReplaceUserPrompts_MoreReplacementsThanUserMessages(t *testing.T) {
	body := []byte(`{
		"messages": [
			{"role": "user", "content": "First"}
		],
		"model": "gpt-4o"
	}`)

	_, err := ReplaceUserPrompts(body, []string{"First replacement", "Extra replacement"})
	require.Error(t, err)
}

func TestReplaceUserPrompts_PreservesModelField(t *testing.T) {
	body := []byte(`{
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "Original"}]}
		],
		"model": "gpt-4o",
		"stream": true
	}`)

	result, err := ReplaceUserPrompts(body, []string{"Replacement"})
	require.NoError(t, err)

	var req CreateChatCompletionRequest
	require.NoError(t, json.Unmarshal(result, &req))
	require.Equal(t, "gpt-4o", req.Model)
	require.NotNil(t, req.Stream)
	require.True(t, *req.Stream)
}

func TestReplaceUserPrompts_NoUserMessages(t *testing.T) {
	body := []byte(`{
		"messages": [
			{"role": "system", "content": "System message"}
		],
		"model": "gpt-4o"
	}`)

	result, err := ReplaceUserPrompts(body, []string{})
	require.NoError(t, err)
	require.JSONEq(t, string(body), string(result))
}

func TestReplaceUserPrompts_StringContent_ReplacesSuccessfully(t *testing.T) {
	body := []byte(`{
		"messages": [
			{"role": "user", "content": "Hello, world!"}
		],
		"model": "gpt-4o"
	}`)

	result, err := ReplaceUserPrompts(body, []string{"Replacement"})
	require.NoError(t, err)

	var req CreateChatCompletionRequest
	require.NoError(t, json.Unmarshal(result, &req))
	require.Len(t, req.Messages, 1)

	var content string
	require.NoError(t, json.Unmarshal(req.Messages[0].Content, &content))
	require.Equal(t, "Replacement", content)
}

func TestReplaceUserPrompts_InvalidJSON(t *testing.T) {
	_, err := ReplaceUserPrompts([]byte(`{invalid json}`), []string{"x"})
	require.Error(t, err)
}

func TestReplaceUserPrompts_EmptyBody(t *testing.T) {
	_, err := ReplaceUserPrompts([]byte(``), []string{"x"})
	require.Error(t, err)
}

func TestReplaceUserPrompts_InvalidMessage(t *testing.T) {
	_, err := ReplaceUserPrompts([]byte(`{"messages": ["bad"], "model": "gpt-4o"}`), []string{"x"})
	require.Error(t, err)
}

func TestReplaceUserPrompts_MessageWithoutContentWithNonEmptyReplacement(t *testing.T) {
	body := []byte(`{"messages": [{"role": "user"}], "model": "gpt-4o"}`)

	result, err := ReplaceUserPrompts(body, []string{"Replacement"})
	require.NoError(t, err)
	require.JSONEq(t, string(body), string(result))
}

func TestReplaceTextParts_InvalidJSON(t *testing.T) {
	_, err := replaceTextParts(json.RawMessage(`"not-an-array"`), "x")
	require.Error(t, err)

	_, err = replaceTextParts(json.RawMessage(`["not-an-object"]`), "x")
	require.Error(t, err)
}

func TestSetField_NonObjectJSON(t *testing.T) {
	_, err := setField(json.RawMessage(`["not-an-object"]`), "content", json.RawMessage(`"x"`))
	require.Error(t, err)
}
