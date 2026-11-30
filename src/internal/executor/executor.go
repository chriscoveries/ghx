package executor

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/brunoborges/ghx/src/internal/authenv"
	"github.com/brunoborges/ghx/src/internal/protocol"
)

// Result holds the output of a gh command execution.
type Result struct {
	Stdout              []byte        `json:"stdout"`
	Stderr              []byte        `json:"stderr"`
	ExitCode            int           `json:"exit_code"`
	Duration            time.Duration `json:"duration_ms"`
	OutputLimitExceeded bool          `json:"-"`
}

// MaxOutputBytes is the raw upper bound from the installed client's 10 MiB
// frame. The daemon checks the JSON envelope and base64 padding separately.
const MaxOutputBytes = protocol.MaxMessageSize / 4 * 3

const OutputLimitMessage = "ghx: combined gh output exceeds the 10 MiB encoded response limit\n"

var errOutputLimit = errors.New("gh output limit exceeded")

// os/exec copies stdout and stderr in separate goroutines. Share one budget
// so either stream can use the available bytes and together they cannot go over.
type outputCapture struct {
	mu       sync.Mutex
	cancel   context.CancelFunc
	bytes    int
	exceeded bool
}

type outputWriter struct {
	capture *outputCapture
	buffer  *bytes.Buffer
}

func (w outputWriter) Write(p []byte) (int, error) {
	c := w.capture
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.exceeded || len(p) > MaxOutputBytes-c.bytes {
		c.exceeded = true
		c.cancel()
		return 0, errOutputLimit
	}
	c.bytes += len(p)
	return w.buffer.Write(p)
}

// Execute runs a gh command with the given arguments and returns its output.
// If workDir is non-empty and absolute, the command runs in that directory.
func Execute(ctx context.Context, ghPath string, args []string, workDir string, env authenv.Environment) *Result {
	start := time.Now()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	cmd := exec.CommandContext(ctx, ghPath, args...)
	// A descendant may inherit the pipes even after gh itself has been killed.
	cmd.WaitDelay = time.Second
	cmd.Env = authenv.Apply(os.Environ(), env)
	if workDir != "" && filepath.IsAbs(workDir) {
		cmd.Dir = workDir
	}
	var stdout, stderr bytes.Buffer
	capture := &outputCapture{cancel: cancel}
	cmd.Stdout = outputWriter{capture: capture, buffer: &stdout}
	cmd.Stderr = outputWriter{capture: capture, buffer: &stderr}

	err := cmd.Run()
	if capture.exceeded {
		// A partial JSON document or archive is not a successful response.
		return &Result{
			Stderr: []byte(OutputLimitMessage), ExitCode: 1,
			Duration: time.Since(start), OutputLimitExceeded: true,
		}
	}

	result := &Result{
		Stdout:   stdout.Bytes(),
		Stderr:   stderr.Bytes(),
		ExitCode: 0,
		Duration: time.Since(start),
	}

	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			result.ExitCode = exitErr.ExitCode()
		} else {
			result.ExitCode = 1
			result.Stderr = append(result.Stderr, []byte("\nghx: "+err.Error())...)
		}
	}

	return result
}

// IsBinaryNotFound reports whether the given gh binary path cannot be found or resolved.
func IsBinaryNotFound(ghPath string) bool {
	_, err := exec.LookPath(ghPath)
	return err != nil && (errors.Is(err, exec.ErrNotFound) || errors.Is(err, exec.ErrDot) || os.IsNotExist(err) || errors.Is(err, fs.ErrNotExist))
}
