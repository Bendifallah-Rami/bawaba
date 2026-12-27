package proxy

import (
	"bytes"
	"encoding/json"
	"unicode/utf8"
)

// tokenCounts is the "usage" field of the OpenAI format.
type tokenCounts struct {
	Input  int `json:"prompt_tokens"`
	Output int `json:"completion_tokens"`
	Total  int `json:"total_tokens"`
}

// billed returns the counts we pay for. OpenAI includes the hidden "thinking"
// tokens in completion_tokens, but Gemini shows them only in the total.
func (c tokenCounts) billed() tokenCounts {
	c.Output = max(c.Output, c.Total-c.Input)
	return c
}

// answerPart is a full answer, or one chunk of a stream.
type answerPart struct {
	Choices []struct {
		Delta   struct{ Content string } // in a stream
		Message struct{ Content string } // in a normal answer
	}
	Usage *tokenCounts
}

// meter watches an answer pass through and counts what it used.
type meter struct {
	counts      *tokenCounts // from the model, nil until they arrive
	outputChars int
	done        bool // the stream reached [DONE]
}

// observe reads one part of the answer. It reports whether the part holds only
// token counts and no text.
func (m *meter) observe(data []byte) (countsOnly bool) {
	var part answerPart
	if json.Unmarshal(data, &part) != nil {
		return false
	}
	for _, c := range part.Choices {
		m.outputChars += utf8.RuneCountInString(c.Delta.Content + c.Message.Content)
	}
	if part.Usage != nil {
		m.counts = part.Usage
	}
	return part.Usage != nil && len(part.Choices) == 0
}

// observeEvent does the same for one SSE event.
func (m *meter) observeEvent(event []byte) (countsOnly bool) {
	for line := range bytes.Lines(event) {
		data, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue
		}
		data = bytes.TrimSpace(data)
		if string(data) == "[DONE]" {
			m.done = true
		} else if m.observe(data) {
			countsOnly = true
		}
	}
	return countsOnly
}

// result returns the model's counts, or an estimate if they never arrived.
func (m *meter) result(inputText string) (counts tokenCounts, estimated bool) {
	if m.counts != nil {
		return m.counts.billed(), false
	}
	return tokenCounts{
		Input:  estimateTokens(utf8.RuneCountInString(inputText)),
		Output: estimateTokens(m.outputChars),
	}, true
}

// estimateTokens uses a common rule: about 4 characters per token, rounded up.
func estimateTokens(chars int) int {
	return (chars + 3) / 4
}
