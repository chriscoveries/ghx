package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/brunoborges/ghx/src/internal/config"
)

// TestMain routes both the snapshot client and its fake gh child here. The
// fixture uses this test executable, so it needs no shell, daemon or network.
func runSnapshotHelper() {
	if len(os.Args) < 2 {
		os.Exit(79)
	}
	switch os.Args[1] {
	case "--ghx-snapshot":
		handleSnapshot(&config.Config{GHPath: os.Args[0]}, os.Args[2:])
	case "api":
		if len(os.Args) < 4 || os.Args[2] != "graphql" || os.Args[3] != "-i" {
			os.Exit(79)
		}
		out, err := base64.StdEncoding.DecodeString(os.Getenv("GHX_TEST_SNAPSHOT_OUTPUT"))
		if err != nil {
			os.Exit(79)
		}
		code, err := strconv.Atoi(os.Getenv("GHX_TEST_SNAPSHOT_EXIT"))
		if err != nil {
			os.Exit(79)
		}
		_, _ = os.Stdout.Write(out)
		os.Exit(code)
	default:
		os.Exit(79)
	}
	os.Exit(0)
}

func TestSnapshotResponseExitContract(t *testing.T) {
	body := "{\r\n\r\n  \"data\": {\"repository\": {\"nameWithOwner\":\"o/r\"}}\n}\n"
	current := "HTTP/2.0 200 OK\r\nContent-Type: application/json\r\n\r\n"
	stale := "HTTP/2.0 200 OK\r\nX-Ghgate-Stale: true\r\nAge: 412\r\n\r\n"
	tests := []struct {
		name       string
		response   string
		args       []string
		childExit  int
		wantExit   int
		wantStdout string
		wantStderr string
	}{
		{name: "current", response: current + body, wantStdout: body},
		{name: "explicit current", response: "HTTP/2.0 200 OK\nX-Ghgate-Stale: false\n\n" + body, wantStdout: body},
		{name: "LF headers before CRLF body", response: "HTTP/1.1 200 OK\nContent-Type: application/json\n\n" + body, wantStdout: body},
		{name: "headerless", response: `{"data":{}}`, wantExit: 1, wantStderr: "HTTP response"},
		{name: "truncated headers", response: "HTTP/2.0 200 OK\r\nX-Ghgate-Stale: true\r\n", wantExit: 1, wantStderr: "HTTP response"},
		{name: "invalid status", response: "not an HTTP status\nX-Ghgate-Stale: false\n\n" + body, wantExit: 1, wantStderr: "HTTP response"},
		{name: "malformed header", response: "HTTP/2.0 200 OK\nmissing colon\n\n" + body, wantExit: 1, wantStderr: "HTTP response"},
		{name: "stale", response: stale + body, wantExit: 3, wantStdout: body, wantStderr: "refusing a stale response"},
		{name: "allow stale", response: stale + body, args: []string{"--allow-stale"}, wantStdout: body, wantStderr: "WARNING stale response"},
		{name: "fresh refuses stale", response: stale + body, args: []string{"--fresh"}, wantExit: 3, wantStdout: body, wantStderr: "refusing a stale response"},
		{name: "fresh conflicts with allow stale", response: stale + body, args: []string{"--fresh", "--allow-stale"}, wantExit: 2, wantStderr: "cannot be combined"},
		{name: "duplicate stale marker", response: "HTTP/2.0 200 OK\nX-Ghgate-Stale: true\nx-ghgate-stale: false\n\n" + body, wantExit: 1, wantStderr: "X-Ghgate-Stale"},
		{name: "invalid stale marker", response: "HTTP/2.0 200 OK\nX-Ghgate-Stale: maybe\n\n" + body, wantExit: 1, wantStderr: "X-Ghgate-Stale"},
		{name: "HTTP failure", response: "HTTP/2.0 403 Forbidden\n\n" + body, wantExit: 1, wantStdout: body, wantStderr: "HTTP 403"},
		{name: "child failure", response: "HTTP/2.0 403 Forbidden\n\n" + body, childExit: 7, wantExit: 7, wantStdout: body, wantStderr: "HTTP 403"},
		{name: "unframed child failure", response: `{"message":"denied"}`, childExit: 5, wantExit: 5, wantStderr: "HTTP response"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GHX_TEST_SNAPSHOT_HELPER", "1")
			t.Setenv("GHX_TEST_SNAPSHOT_OUTPUT", base64.StdEncoding.EncodeToString([]byte(tt.response)))
			t.Setenv("GHX_TEST_SNAPSHOT_EXIT", strconv.Itoa(tt.childExit))
			t.Setenv("GHX_GATE_ADDR", "")
			t.Setenv("GHX_GATE_DIR", "")
			ledger := filepath.Join(t.TempDir(), "calls.jsonl")
			t.Setenv("GHX_CALL_LOG", ledger)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"--ghx-snapshot", "-R", "o/r"}, tt.args...)...)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			code := 0
			if err != nil {
				if exit, ok := err.(*exec.ExitError); ok {
					code = exit.ExitCode()
				} else {
					t.Fatal(err)
				}
			}
			if code != tt.wantExit || stdout.String() != tt.wantStdout {
				t.Fatalf("exit=%d want=%d; stdout=%q want=%q; stderr=%q", code, tt.wantExit, stdout.String(), tt.wantStdout, stderr.String())
			}
			if !strings.Contains(stderr.String(), tt.wantStderr) || (tt.wantStderr == "" && stderr.Len() != 0) {
				t.Fatalf("stderr=%q want substring %q", stderr.String(), tt.wantStderr)
			}
			if tt.wantExit == 2 {
				if _, err := os.Stat(ledger); !os.IsNotExist(err) {
					t.Fatalf("invalid arguments started a call: %v", err)
				}
				return
			}
			records, err := os.ReadFile(ledger)
			if err != nil {
				t.Fatal(err)
			}
			lines := bytes.Split(bytes.TrimSpace(records), []byte("\n"))
			if len(lines) != 2 {
				t.Fatalf("want start and finish records, got %s", records)
			}
			var finish struct {
				Event string `json:"event"`
				Exit  int    `json:"exit"`
			}
			if err := json.Unmarshal(lines[1], &finish); err != nil {
				t.Fatal(err)
			}
			if finish.Event != "finish" || finish.Exit != tt.wantExit {
				t.Fatalf("completion ledger recorded %+v, want exit %d", finish, tt.wantExit)
			}
		})
	}
}
