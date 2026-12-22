package openai

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

const (
	eventTextDelta  = "response.output_text.delta"
	eventCompleted  = "response.completed"
	eventFailed     = "response.failed"
	eventIncomplete = "response.incomplete"
	eventError      = "error"

	maxStreamBytes = 16 << 20
	unknownReason  = "no reason given"
)

var dataPrefix = []byte("data:")

// readStream collects the answer text of a server-sent event stream. The error is nil only
// after a completed response; the text read before a failure is returned with it.
func readStream(body io.Reader) (string, error) {
	r := bufio.NewReader(io.LimitReader(body, maxStreamBytes))
	var answer strings.Builder
	for {
		line, readErr := r.ReadBytes('\n')
		if data, ok := bytes.CutPrefix(line, dataPrefix); ok {
			if done, err := handleEvent(data, &answer); done {
				return answer.String(), err
			}
		}
		if errors.Is(readErr, io.EOF) {
			return answer.String(), errors.New("the stream ended before the response was completed")
		}
		if readErr != nil {
			return answer.String(), fmt.Errorf("read stream: %w", readErr)
		}
	}
}

// handleEvent reports done when the event ends the response. Only the type is decoded
// first, so an unknown event with other field types is skipped.
func handleEvent(data []byte, answer *strings.Builder) (done bool, err error) {
	var event struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(data, &event) != nil {
		return false, nil
	}
	switch event.Type {
	case eventTextDelta:
		var body struct {
			Delta string `json:"delta"`
		}
		_ = json.Unmarshal(data, &body)
		answer.WriteString(body.Delta)
		return false, nil
	case eventCompleted:
		return true, nil
	case eventFailed, eventIncomplete, eventError:
		return true, fmt.Errorf("%s: %s", event.Type, failureReason(data))
	}
	return false, nil
}

func failureReason(data []byte) string {
	type apiError struct {
		Message string `json:"message"`
	}
	var body struct {
		Message  string   `json:"message"`
		Error    apiError `json:"error"`
		Response struct {
			Error             apiError `json:"error"`
			IncompleteDetails struct {
				Reason string `json:"reason"`
			} `json:"incomplete_details"`
		} `json:"response"`
	}
	// A field of an unexpected type leaves the others readable.
	_ = json.Unmarshal(data, &body)
	for _, reason := range []string{body.Response.Error.Message, body.Response.IncompleteDetails.Reason, body.Error.Message, body.Message} {
		if reason != "" {
			return reason
		}
	}
	return unknownReason
}
