package proxy

import (
	"encoding/json"
	"errors"
)

// chatRequest is what the gateway needs to know about a client request.
type chatRequest struct {
	model      string
	wantsUsage bool   // the client asked for token counts in the stream
	inputText  string // used only to estimate tokens
	body       []byte // what we send to the model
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

	var stream bool
	if raw, ok := fields["stream"]; ok {
		if err := json.Unmarshal(raw, &stream); err != nil {
			return chatRequest{}, errors.New("the stream field is invalid")
		}
	}
	if stream {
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

	var err error
	req.body, err = json.Marshal(fields)
	return req, err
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
