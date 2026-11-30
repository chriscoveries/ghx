//go:build !windows

package daemon

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/brunoborges/ghx/src/internal/authenv"
	"github.com/brunoborges/ghx/src/internal/config"
	"github.com/brunoborges/ghx/src/internal/executor"
	"github.com/brunoborges/ghx/src/internal/protocol"
)

func TestSignalShutdownProcess(t *testing.T) {
	dir := os.Getenv("GHX_TEST_SIGNAL_DAEMON")
	if dir == "" {
		return
	}
	cfg := config.DefaultConfig()
	cfg.SocketPath = filepath.Join(dir, "ghxd.sock")
	cfg.PIDFile = filepath.Join(dir, "ghxd.pid")
	cfg.DashboardPort = 0
	s := NewServer(cfg, "test", os.Args[0])
	s.handler.execute = func(ctx context.Context, _ string, _ []string, _ string, _ authenv.Environment) *executor.Result {
		fmt.Println("executing")
		<-ctx.Done()
		if err := os.WriteFile(filepath.Join(dir, "cancelled"), nil, 0600); err != nil {
			os.Exit(4)
		}
		// Simulate a worker that never returns, even after cancellation.
		select {}
	}
	if err := s.Run(); err == nil || !strings.Contains(err.Error(), "daemon shutdown timed out") {
		fmt.Fprintln(os.Stderr, "unexpected shutdown result:", err)
		os.Exit(3)
	}
	os.Exit(0)
}

func TestSIGTERMExitsWithHungWorker(t *testing.T) {
	dir := t.TempDir()
	socket := filepath.Join(dir, "ghxd.sock")
	cmd := exec.Command(os.Args[0], "-test.run=^TestSignalShutdownProcess$")
	cmd.Env = append(os.Environ(), "GHX_TEST_SIGNAL_DAEMON="+dir, "GORACE=atexit_sleep_ms=0")
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	finished := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(finished)
	}()
	defer func() {
		cmd.Process.Kill()
		<-finished
	}()

	var conn net.Conn
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		conn, err = net.DialTimeout("unix", socket, 50*time.Millisecond)
		if err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := protocol.WriteMessage(conn, &protocol.Request{
		Type: protocol.TypeExec, Args: []string{"version"}, NoCache: true,
	}); err != nil {
		t.Fatal(err)
	}
	ready := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(stdout).ReadString('\n')
		ready <- strings.TrimSpace(line)
	}()
	select {
	case line := <-ready:
		if line != "executing" {
			t.Fatalf("unexpected worker readiness: %q", line)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not start")
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-finished:
		if waitErr != nil {
			t.Fatal(waitErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("daemon remained alive for ten seconds after SIGTERM")
	}
	if _, err := os.Stat(filepath.Join(dir, "cancelled")); err != nil {
		t.Fatalf("worker did not receive shutdown cancellation: %v", err)
	}
	for _, name := range []string{"ghxd.sock", "ghxd.pid"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("shutdown retained %s: %v", name, err)
		}
	}
}
