package daemon

import (
	"strings"
	"testing"

	"github.com/brunoborges/ghx/src/internal/protocol"
)

func TestOversizeAnswerLeavesFittingResponsesUntouched(t *testing.T) {
	small := &protocol.Response{Stdout: []byte("ok"), ExitCode: 0, Cached: true}
	if got := oversizeAnswer(small); got != small {
		t.Fatalf("fitting response was replaced: %+v", got)
	}
	if oversizeAnswer(nil) != nil {
		t.Fatal("nil response must stay nil")
	}
}

func TestOversizeAnswerNamesSizeAndLimit(t *testing.T) {
	big := make([]byte, protocol.MaxMessageSize+1)
	resp := &protocol.Response{Stdout: big, ExitCode: 0}
	got := oversizeAnswer(resp)
	if got == resp {
		t.Fatal("over-limit response was not replaced")
	}
	if len(got.Stdout) != 0 {
		t.Fatalf("oversize stdout still present: %d bytes", len(got.Stdout))
	}
	if got.ExitCode == 0 {
		t.Fatal("undeliverable output must not report success")
	}
	text := string(got.Stderr)
	if !strings.Contains(text, "10485761 bytes") {
		t.Errorf("error does not name the size: %q", text)
	}
	if !strings.Contains(text, "10485760-byte") {
		t.Errorf("error does not name the limit: %q", text)
	}
	if !protocol.ExecResponseFits(got.Stdout, got.Stderr, got.ExitCode) {
		t.Fatal("the replacement answer itself must fit the IPC limit")
	}
}

func TestOversizeAnswerCountsStderrTowardTheSize(t *testing.T) {
	big := make([]byte, protocol.MaxMessageSize+1)
	resp := &protocol.Response{Stderr: big, ExitCode: 1}
	got := oversizeAnswer(resp)
	if got == resp {
		t.Fatal("over-limit stderr was not replaced")
	}
	if !strings.Contains(string(got.Stderr), "10485761 bytes") {
		t.Errorf("size counts stdout plus stderr: %q", got.Stderr)
	}
}
