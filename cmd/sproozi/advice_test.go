package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// A list whose entries hold "; " stays the error; what to do next is the last line.
func TestJSONErrorsKeepTheirList(t *testing.T) {
	text := `stop would leave something out:
  ".git": an unfinished merge; the files are saved
The session runs on as it was; stop with --anyway`
	var out bytes.Buffer
	writeJSONError(errors.New(text), 1, &out)
	var got struct{ Error, Next string }
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	message, next := got.Error, got.Next
	if !strings.HasSuffix(message, "The session runs on as it was") || next != "stop with --anyway" {
		t.Errorf("message %q, next %q", message, next)
	}
}
