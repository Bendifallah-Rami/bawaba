package proxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
)

const maxAnswers = 128 // same as OpenAI

// chatRequest is what the gateway needs to know about a client request.
type chatRequest struct {
	model      string
	stream     bool
	wantsUsage bool   // the client asked for token counts in the stream
	inputText  string // used only to estimate tokens
	maxOutput  int    // limit chosen by the client, 0 = none
	answers    int    // number of answers asked for ("n")
	fields     map[string]json.RawMessage
}

// parseRequest reads the client's body. For a stream, it also asks the model
// for token counts, because without them we cannot bill.
func parseRequest(body []byte) (chatRequest, error) {
	// A map matches "model" exactly. A struct would also accept "MODEL", so a
	// client could send both, use one model and be billed for the other.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return chatRequest{}, errors.New("invalid JSON body")
	}

	var req chatRequest
	if err := json.Unmarshal(fields["model"], &req.model); err != nil || req.model == "" {
		return chatRequest{}, errors.New("the model field is missing or invalid")
	}
	req.inputText = messagesText(fields["messages"])

	// OpenAI has an old and a new name for the same limit.
	oldLimit, err := optionalInt(fields, "max_tokens")
	if err != nil {
		return chatRequest{}, err
	}
	newLimit, err := optionalInt(fields, "max_completion_tokens")
	if err != nil {
		return chatRequest{}, err
	}
	req.maxOutput = max(oldLimit, newLimit)

	answers, err := optionalInt(fields, "n")
	if err != nil {
		return chatRequest{}, err
	}
	if answers > maxAnswers {
		return chatRequest{}, fmt.Errorf("the n field cannot be above %d", maxAnswers)
	}
	req.answers = max(answers, 1)

	if raw, ok := fields["stream"]; ok {
		if err := json.Unmarshal(raw, &req.stream); err != nil {
			return chatRequest{}, errors.New("the stream field is invalid")
		}
	}
	if req.stream {
		options := map[string]any{}
		if raw, ok := fields["stream_options"]; ok {
			if err := json.Unmarshal(raw, &options); err != nil {
				return chatRequest{}, errors.New("the stream_options field is invalid")
			}
		}
		if options == nil { // the client sent "stream_options": null
			options = map[string]any{}
		}
		req.wantsUsage, _ = options["include_usage"].(bool)
		options["include_usage"] = true

		raw, err := json.Marshal(options)
		if err != nil {
			return chatRequest{}, err
		}
		fields["stream_options"] = raw
	}

	req.fields = fields
	return req, nil
}

// cacheable reports whether the client wants the same answer each time. With a
// higher temperature, it expects a new answer for the same question.
func (r chatRequest) cacheable() bool {
	var temperature *float64
	err := json.Unmarshal(r.fields["temperature"], &temperature)
	return err == nil && temperature != nil && *temperature == 0
}

// identity returns the same bytes for two requests that must get the same
// answer. JSON maps are written in sorted order.
func (r chatRequest) identity() ([]byte, error) {
	body, err := json.Marshal(r.fields)
	return fmt.Appendf(body, "|%t", r.wantsUsage), err
}

// bodyFor returns what we send to the model with this name.
func (r chatRequest) bodyFor(model string) ([]byte, error) {
	name, err := json.Marshal(model)
	if err != nil {
		return nil, err
	}
	fields := maps.Clone(r.fields)
	fields["model"] = name
	return json.Marshal(fields)
}

// maxTokens returns the most tokens a model can use for this body.
func (r chatRequest) maxTokens(body []byte, contextSize int) (input, output int) {
	// A token is at least one byte, so text never has more tokens than bytes.
	input = min(len(body), contextSize)

	output = contextSize
	if r.maxOutput > 0 {
		output = min(r.maxOutput, contextSize)
	}
	return input, output * r.answers
}

// optionalInt reads a whole number above 0. It returns 0 if the field is absent.
func optionalInt(fields map[string]json.RawMessage, name string) (int, error) {
	raw, ok := fields[name]
	if !ok || string(raw) == "null" {
		return 0, nil
	}
	var n int
	if err := json.Unmarshal(raw, &n); err != nil || n < 1 {
		return 0, fmt.Errorf("the %s field must be a whole number above 0", name)
	}
	return n, nil
}

// messagesText joins the text of all messages. Content is either a string or a
// list of parts. Anything else is ignored: this is only for an estimate.
func messagesText(raw json.RawMessage) string {
	var messages []struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &messages) != nil {
		return ""
	}

	var all string
	for _, m := range messages {
		var text string
		var parts []struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(m.Content, &text) == nil {
			all += text
		} else if json.Unmarshal(m.Content, &parts) == nil {
			for _, p := range parts {
				all += p.Text
			}
		}
	}
	return all
}
