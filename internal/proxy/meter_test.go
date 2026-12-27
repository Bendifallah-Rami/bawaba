package proxy

import "testing"

func TestTokenCounts(t *testing.T) {
	tests := map[string]struct {
		event         string
		input, output int
	}{
		"Gemini without thinking": {`"usage":{"completion_tokens":9,"prompt_tokens":3,"total_tokens":12}`, 3, 9},
		// Real answer: 4 visible tokens and 389 thinking tokens.
		"Gemini with thinking": {`"usage":{"completion_tokens":4,"prompt_tokens":36,"total_tokens":429}`, 36, 393},
		// OpenAI already includes the thinking tokens.
		"OpenAI with thinking": {`"usage":{"completion_tokens":400,"prompt_tokens":36,"total_tokens":436,"completion_tokens_details":{"reasoning_tokens":390}}`, 36, 400},
		"no total":             {`"usage":{"completion_tokens":9,"prompt_tokens":3}`, 3, 9},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var m meter
			m.observeEvent([]byte(`data: {"choices":[],` + test.event + "}\n\n"))
			counts, estimated := m.result("")
			if counts.Input != test.input || counts.Output != test.output || estimated {
				t.Errorf("got %+v (estimated %t), want %d in and %d out", counts, estimated, test.input, test.output)
			}
		})
	}
}
