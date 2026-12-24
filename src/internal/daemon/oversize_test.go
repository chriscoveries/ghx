package daemon

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"github.com/brunoborges/ghx/src/internal/protocol"
)

// wantWireSize recomputes the sent message size from first principles, so the
// tests do not borrow the number they check from the code under test.
func wantWireSize(stdout, stderr []byte, exitCode int) int {
	size := len(`{"exit_code":,"cached":false}`) + len(fmt.Sprint(exitCode))
	if len(stdout) > 0 {
		size += len(`,"stdout":""`) + base64.StdEncoding.EncodedLen(len(stdout))
	}
	if len(stderr) > 0 {
		size += len(`,"stderr":""`) + base64.StdEncoding.EncodedLen(len(stderr))
	}
	return size
}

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
	want := wantWireSize(big, nil, 0)
	if !strings.Contains(text, fmt.Sprintf("%d bytes as sent", want)) {
		t.Errorf("error does not name the size as sent (%d): %q", want, text)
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
	want := wantWireSize(nil, big, 1)
	if !strings.Contains(string(got.Stderr), fmt.Sprintf("%d bytes as sent", want)) {
		t.Errorf("size counts stdout plus stderr as sent (%d): %q", want, got.Stderr)
	}
}

func TestOversizeAnswerReplacesRawSizesUnderTheLimit(t *testing.T) {
	// 8 MiB of raw output is under the IPC message limit, but base64 on the
	// wire it is a third larger and no longer fits. The message must name the
	// size as sent, which is larger than the limit it is compared against.
	big := make([]byte, 8*1024*1024)
	if len(big) >= protocol.MaxMessageSize {
		t.Fatal("the regression case needs a raw size under the limit")
	}
	resp := &protocol.Response{Stdout: big, ExitCode: 0}
	got := oversizeAnswer(resp)
	if got == resp {
		t.Fatal("raw-under-limit response that overflows as sent was not replaced")
	}
	text := string(got.Stderr)
	want := wantWireSize(big, nil, 0)
	if want <= protocol.MaxMessageSize {
		t.Fatalf("test premise broken: wire size %d fits the limit", want)
	}
	if !strings.Contains(text, fmt.Sprintf("%d bytes as sent", want)) {
		t.Errorf("error does not name the wire size %d: %q", want, text)
	}
	if !protocol.ExecResponseFits(got.Stdout, got.Stderr, got.ExitCode) {
		t.Fatal("the replacement answer itself must fit the IPC limit")
	}
}
